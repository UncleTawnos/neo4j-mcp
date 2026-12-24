// Copyright (c) "Neo4j"
// Neo4j Sweden AB [http://neo4j.com]

package cypher

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode"

	"github.com/neo4j/mcp/internal/config"
	"github.com/neo4j/mcp/internal/tools"
	"github.com/neo4j/neo4j-go-driver/v6/neo4j"
)

// builtInFunctionsQuery returns which of the given lowercased function names are built-in Cypher functions.
// Built-in names are matched case-insensitively because Cypher resolves built-in functions that way
// (e.g. POINT.DISTANCE is point.distance).
const builtInFunctionsQuery = "SHOW FUNCTIONS YIELD name, isBuiltIn WHERE isBuiltIn AND toLower(name) IN $names RETURN toLower(name) AS name"

// errUnterminated is returned when plan text ends inside a string literal or a backtick-quoted identifier.
var errUnterminated = errors.New("unterminated quoted text in plan")

// checkReadPlan inspects the EXPLAIN plan of a read-cypher query and returns a non-empty reason when the query
// must be rejected. It rejects:
//   - any LoadCSV operator, since LOAD CSV makes the server fetch a URL or read a file;
//   - any procedure call whose name is not in deps.ReadCypherAllowedProcedures;
//   - any namespaced function call (e.g. apoc.load.json(...)) that is neither in deps.ReadCypherAllowedFunctions
//     nor a built-in Cypher function according to SHOW FUNCTIONS.
//
// Names are read from the plan, not from the query text: Neo4j strips comments, normalizes backtick-quoted
// names and replaces string literals with parameters, so look-alike text in the query does not reach the check.
// An error means the plan could not be verified; callers must reject the query in that case too.
func checkReadPlan(ctx context.Context, deps *tools.ToolDependencies, plan neo4j.Plan) (string, error) {
	reason, unlisted, err := inspectPlan(plan, deps.ReadCypherAllowedProcedures, deps.ReadCypherAllowedFunctions)
	if err != nil || reason != "" || len(unlisted) == 0 {
		return reason, err
	}

	names := make([]string, len(unlisted))
	for i, name := range unlisted {
		names[i] = strings.ToLower(name)
	}
	records, err := deps.DBService.ExecuteReadQuery(ctx, builtInFunctionsQuery, map[string]any{"names": names})
	if err != nil {
		return "", fmt.Errorf("listing built-in functions: %w", err)
	}
	builtIn := make(map[string]bool, len(records))
	for _, record := range records {
		if name, ok := record.AsMap()["name"].(string); ok {
			builtIn[name] = true
		}
	}
	for i, name := range unlisted {
		if !builtIn[names[i]] {
			return fmt.Sprintf("function %s is not a built-in function and is not in the allowed functions (NEO4J_MCP_READ_CYPHER_ALLOWED_FUNCTIONS)", name), nil
		}
	}
	return "", nil
}

// inspectPlan walks the plan tree. It returns a reason for LoadCSV operators and procedures outside the allowlist,
// and otherwise the namespaced function names not in the function allowlist, which still have to be checked
// against the built-in functions.
func inspectPlan(plan neo4j.Plan, allowedProcedures, allowedFunctions config.NameAllowlist) (string, []string, error) {
	if plan == nil {
		return "", nil, errors.New("no execution plan returned for the query")
	}

	seen := map[string]bool{}
	var unlisted []string

	var walk func(p neo4j.Plan) (string, error)
	walk = func(p neo4j.Plan) (string, error) {
		// Operators are reported as "<name>@<database>", e.g. "LoadCSV@neo4j".
		operator, _, _ := strings.Cut(p.Operator(), "@")
		if operator == "LoadCSV" {
			return "LOAD CSV is not allowed", nil
		}

		args := p.Arguments()
		isProcedureCall := operator == "ProcedureCall"
		if isProcedureCall {
			if _, ok := args["Details"].(string); !ok {
				return "", errors.New("procedure call without details in plan")
			}
		}

		// Expressions can appear in any argument (e.g. "Details" or a Sort's "Order"), so every string
		// argument is scanned. "string-representation" is skipped: it repeats the details in a table
		// whose cells are wrapped across lines, which would split names.
		for key, value := range args {
			text, ok := value.(string)
			if !ok || key == "string-representation" {
				continue
			}
			if isProcedureCall && key == "Details" {
				name, rest, err := leadingCallName(text)
				if err != nil {
					return "", fmt.Errorf("reading procedure name from plan: %w", err)
				}
				if !allowedProcedures.Allows(name) {
					return fmt.Sprintf("procedure %s is not in the allowed procedures (NEO4J_MCP_READ_CYPHER_ALLOWED_PROCEDURES)", name), nil
				}
				text = rest // the arguments may still call functions
			}
			calls, err := namespacedCalls(text)
			if err != nil {
				return "", err
			}
			for _, name := range calls {
				if !allowedFunctions.Allows(name) && !seen[name] {
					seen[name] = true
					unlisted = append(unlisted, name)
				}
			}
		}

		for _, child := range p.Children() {
			if reason, err := walk(child); reason != "" || err != nil {
				return reason, err
			}
		}
		return "", nil
	}

	reason, err := walk(plan)
	if reason != "" || err != nil {
		return reason, nil, err
	}
	return "", unlisted, nil
}

// planLexer scans plan text such as "apoc.text.join($autolist_0, $autostring_1) AS `x`".
type planLexer struct {
	r []rune
	i int
}

func isIdentStart(c rune) bool { return c == '_' || unicode.IsLetter(c) }
func isIdentPart(c rune) bool  { return c == '_' || unicode.IsLetter(c) || unicode.IsDigit(c) }

// namespacedCalls returns the names of calls with at least two dotted segments (e.g. apoc.load.json) in text.
// String literals and parameters are skipped; backtick-quoted segments count as name segments, so
// `apoc`.`load`.`json`( is a call while a quoted alias such as `apoc.load.json(` is not.
func namespacedCalls(text string) ([]string, error) {
	l := &planLexer{r: []rune(text)}
	var names []string
	for l.i < len(l.r) {
		c := l.r[l.i]
		switch {
		case c == '\'' || c == '"':
			if err := l.skipString(c); err != nil {
				return nil, err
			}
		case c == '$':
			l.i++
			if l.i < len(l.r) && (isIdentPart(l.r[l.i]) || l.r[l.i] == '`') {
				if _, err := l.readSegment(); err != nil {
					return nil, err
				}
			}
		case isIdentStart(c) || c == '`':
			segments, err := l.readName()
			if err != nil {
				return nil, err
			}
			if len(segments) > 1 && l.nextIsParen() {
				names = append(names, strings.Join(segments, "."))
			}
		case unicode.IsDigit(c):
			for l.i < len(l.r) && (isIdentPart(l.r[l.i]) || l.r[l.i] == '.') {
				l.i++
			}
		default:
			l.i++
		}
	}
	return names, nil
}

// leadingCallName reads the procedure name at the start of a ProcedureCall's details,
// e.g. "db.labels" from "db.labels() :: (label :: STRING)", and returns the text after the name.
func leadingCallName(text string) (string, string, error) {
	l := &planLexer{r: []rune(strings.TrimSpace(text))}
	if len(l.r) == 0 || (!isIdentStart(l.r[0]) && l.r[0] != '`') {
		return "", "", fmt.Errorf("unexpected procedure details %q", text)
	}
	segments, err := l.readName()
	if err != nil {
		return "", "", err
	}
	if !l.nextIsParen() {
		return "", "", fmt.Errorf("unexpected procedure details %q", text)
	}
	return strings.Join(segments, "."), string(l.r[l.i:]), nil
}

// readName reads dot-separated identifier segments starting at the current position.
func (l *planLexer) readName() ([]string, error) {
	var segments []string
	for {
		segment, err := l.readSegment()
		if err != nil {
			return nil, err
		}
		segments = append(segments, segment)
		if l.i+1 < len(l.r) && l.r[l.i] == '.' && (isIdentStart(l.r[l.i+1]) || l.r[l.i+1] == '`') {
			l.i++
			continue
		}
		return segments, nil
	}
}

// readSegment reads one plain or backtick-quoted identifier; a doubled backtick inside quotes is a literal backtick.
func (l *planLexer) readSegment() (string, error) {
	if l.r[l.i] != '`' {
		start := l.i
		for l.i < len(l.r) && isIdentPart(l.r[l.i]) {
			l.i++
		}
		return string(l.r[start:l.i]), nil
	}
	var b strings.Builder
	for l.i++; l.i < len(l.r); l.i++ {
		if l.r[l.i] != '`' {
			b.WriteRune(l.r[l.i])
			continue
		}
		if l.i+1 < len(l.r) && l.r[l.i+1] == '`' {
			b.WriteRune('`')
			l.i++
			continue
		}
		l.i++
		return b.String(), nil
	}
	return "", errUnterminated
}

// skipString skips a string literal opened by quote, honouring backslash escapes.
func (l *planLexer) skipString(quote rune) error {
	for l.i++; l.i < len(l.r); l.i++ {
		switch l.r[l.i] {
		case '\\':
			l.i++
		case quote:
			l.i++
			return nil
		}
	}
	return errUnterminated
}

// nextIsParen reports whether the next non-space character is an opening parenthesis.
func (l *planLexer) nextIsParen() bool {
	j := l.i
	for j < len(l.r) && unicode.IsSpace(l.r[j]) {
		j++
	}
	return j < len(l.r) && l.r[j] == '('
}
