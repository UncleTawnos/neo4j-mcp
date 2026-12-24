// Copyright (c) "Neo4j"
// Neo4j Sweden AB [http://neo4j.com]

package cypher

import (
	"context"
	"errors"
	"fmt"
	"regexp"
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

// errProcedureCallText is returned for Neo4j 5's unscannable rendering of a procedure call inside an expression.
var errProcedureCallText = errors.New("procedure call inside a subquery expression printed in a form that cannot be checked (Neo4j 5); move the CALL out of the list comprehension, quantifier, reduce() or CASE")

// loadCSVPattern finds LOAD CSV anywhere in plan text, quoted or not, as a backstop to the lexer.
var loadCSVPattern = regexp.MustCompile(`(?i)\bLOAD\s+CSV\b`)

// checkReadPlan inspects the EXPLAIN plan of a read-cypher query and returns a non-empty reason when the query
// must be rejected. It rejects:
//   - any LoadCSV operator, since LOAD CSV makes the server fetch a URL or read a file;
//   - any Show* operator (SHOW SETTINGS, SHOW PROCEDURES, ...), which reports server configuration and activity;
//   - any Terminate* operator (TERMINATE TRANSACTIONS), which kills other sessions' transactions;
//   - any procedure call whose name is not in deps.ReadCypherAllowedProcedures;
//   - the same LOAD CSV, SHOW, TERMINATE and procedure calls inside a subquery expression that Neo4j prints as argument
//     text instead of planning it as operators (see scanPlanText);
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

// inspectPlan walks the plan tree. It returns a reason for LOAD CSV, SHOW and TERMINATE commands and procedures outside the allowlist,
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
		// SHOW SETTINGS, SHOW PROCEDURES, SHOW TRANSACTIONS and the like are READ_ONLY but expose
		// server configuration and activity.
		if strings.HasPrefix(operator, "Show") {
			return "SHOW commands are not allowed", nil
		}
		// TERMINATE TRANSACTIONS is READ_ONLY too, yet kills other sessions' transactions.
		if strings.HasPrefix(operator, "Terminate") {
			return "TERMINATE commands are not allowed", nil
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
			// Also matches inside quotes: string literals are parameterized in plans, so this only costs
			// look-alike quoted names, and it still holds if the lexer below were misled.
			if loadCSVPattern.MatchString(text) {
				return "LOAD CSV is not allowed", nil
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
			found, err := scanPlanText(text)
			if err != nil {
				return "", err
			}
			if found.loadCSV {
				return "LOAD CSV is not allowed", nil
			}
			if found.show {
				return "SHOW commands are not allowed", nil
			}
			if found.terminate {
				return "TERMINATE commands are not allowed", nil
			}
			for _, name := range found.procedures {
				if !allowedProcedures.Allows(name) {
					return fmt.Sprintf("procedure %s is not in the allowed procedures (NEO4J_MCP_READ_CYPHER_ALLOWED_PROCEDURES)", name), nil
				}
			}
			for _, name := range found.functions {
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

// planText is what scanPlanText finds in one plan argument.
type planText struct {
	functions  []string // namespaced function calls, e.g. apoc.text.join
	procedures []string // procedure calls written inside an expression
	loadCSV    bool     // a LOAD CSV clause inside an expression
	show       bool     // a SHOW command inside an expression
	terminate  bool     // a TERMINATE command inside an expression
}

// operatorKeywords are the keywords that can follow a variable named call, show or terminate in an expression;
// any other word after CALL, SHOW or TERMINATE is read as a procedure call or a command.
var operatorKeywords = map[string]bool{
	"AS": true, "AND": true, "OR": true, "XOR": true, "IN": true, "IS": true, "CONTAINS": true,
	"STARTS": true, "ENDS": true, "ASC": true, "DESC": true, "ASCENDING": true, "DESCENDING": true,
}

// scanPlanText scans one plan argument for calls and clauses.
//
// Namespaced function calls are names with at least two dotted segments followed by "(" (e.g. apoc.load.json(...)).
// A subquery expression (COLLECT/EXISTS/COUNT { ... }) nested in a list comprehension, a quantifier, reduce() or
// CASE gets no operators of its own: Neo4j prints the whole subquery as text inside the argument, so its clauses
// are found here too. A LOAD CSV clause appears as "LOAD CSV", a SHOW command as "SHOW <word>", a TERMINATE
// command as "TERMINATE <word>", and a procedure
// call as "CALL name(" (Neo4j 2025+). Neo4j 5 prints such a procedure call as "ResolvedCall(...)", an AST dump
// with unquoted names, so that form returns errProcedureCallText.
//
// String literals and parameters are skipped; backtick-quoted segments count as name segments, so
// `apoc`.`load`.`json`( is a call while a quoted alias such as `apoc.load.json(` is not, and a quoted `CALL`
// is not a keyword.
func scanPlanText(text string) (planText, error) {
	l := &planLexer{r: []rune(text)}
	var found planText
	prev := "" // the previous unquoted one-segment word, when only whitespace follows it
	for l.i < len(l.r) {
		c := l.r[l.i]
		switch {
		case unicode.IsSpace(c):
			l.i++
			continue // keeps prev, so "LOAD   CSV" and "LOAD\nCSV" are one keyword sequence
		case c == '\'' || c == '"':
			if err := l.skipString(c); err != nil {
				return planText{}, err
			}
		case c == '$':
			l.i++
			if l.i < len(l.r) && (isIdentPart(l.r[l.i]) || l.r[l.i] == '`') {
				if _, err := l.readSegment(); err != nil {
					return planText{}, err
				}
			}
		case isIdentStart(c) || c == '`':
			quoted := c == '`'
			segments, err := l.readName()
			if err != nil {
				return planText{}, err
			}
			word := ""
			if !quoted && len(segments) == 1 {
				word = strings.ToUpper(segments[0])
			}
			name := strings.Join(segments, ".")
			switch {
			case prev == "LOAD" && word == "CSV":
				found.loadCSV = true
			case prev == "SHOW" && !quoted && !operatorKeywords[word]:
				found.show = true
			case prev == "TERMINATE" && !quoted && !operatorKeywords[word]:
				found.terminate = true
			case prev == "CALL" && !operatorKeywords[word] && l.nextIsParen():
				found.procedures = append(found.procedures, name)
			case (word == "RESOLVEDCALL" || word == "UNRESOLVEDCALL") && l.nextIsParen():
				// Neo4j 5 prints a procedure call inside an expression as an AST dump in which names are not
				// quoted (e.g. "Variable(a')" for the alias `a'`), so the text after it cannot be scanned.
				return planText{}, errProcedureCallText
			case len(segments) > 1 && l.nextIsParen():
				found.functions = append(found.functions, name)
			}
			prev = word
			continue
		case unicode.IsDigit(c):
			for l.i < len(l.r) && (isIdentPart(l.r[l.i]) || l.r[l.i] == '.') {
				l.i++
			}
		default:
			l.i++
		}
		prev = ""
	}
	return found, nil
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
