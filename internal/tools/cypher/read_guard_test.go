// Copyright (c) "Neo4j"
// Neo4j Sweden AB [http://neo4j.com]

package cypher_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	analytics "github.com/neo4j/mcp/internal/analytics/mocks"
	"github.com/neo4j/mcp/internal/config"
	db "github.com/neo4j/mcp/internal/database/mocks"
	"github.com/neo4j/mcp/internal/tools"
	"github.com/neo4j/mcp/internal/tools/cypher"
	"github.com/neo4j/neo4j-go-driver/v6/neo4j"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

// fakePlan is an EXPLAIN plan node. Operators carry the "@neo4j" suffix and argument shapes that
// Neo4j 2026.10.1 returns for the same queries.
type fakePlan struct {
	operator string
	args     map[string]any
	children []neo4j.Plan
}

func (p fakePlan) Operator() string          { return p.operator }
func (p fakePlan) Arguments() map[string]any { return p.args }
func (p fakePlan) Identifiers() []string     { return nil }
func (p fakePlan) Children() []neo4j.Plan    { return p.children }
func node(operator, details string, children ...neo4j.Plan) fakePlan {
	return fakePlan{operator: operator + "@neo4j", args: map[string]any{"Details": details, "EstimatedRows": 10.0, "Id": int64(1)}, children: children}
}

// produce wraps an operator in the root ProduceResults node, including the planner metadata Neo4j adds to it.
func produce(child neo4j.Plan) fakePlan {
	root := node("ProduceResults", "x", child)
	root.args["planner"] = "COST"
	root.args["runtime-version"] = "2026.10.1"
	root.args["string-representation"] = "| +ProcedureCall | 1 | apoc.load.json($autostring_0) :: (value :: MAP) |"
	return root
}

// simplePlan is the plan of a query without procedure or function calls.
func simplePlan() neo4j.Plan {
	return produce(node("Filter", "n.name = $autostring_0", node("NodeByLabelScan", "n:Person")))
}

// builtInFunctions are the lowercased names the fake SHOW FUNCTIONS reports as built-in.
var builtInFunctions = map[string]bool{"point.distance": true, "datetime.fromepoch": true, "coll.sort": true}

// fakeDB answers ExplainQuery with plan and ExecuteReadQuery with built-in functions for SHOW FUNCTIONS.
// It reports whether the user query itself was executed.
func fakeDB(t *testing.T, plan neo4j.Plan, showFunctionsErr error) (*db.MockService, *bool) {
	ctrl := gomock.NewController(t)
	mockDB := db.NewMockService(ctrl)
	executed := false
	mockDB.EXPECT().ExplainQuery(gomock.Any(), "QUERY", gomock.Any()).Return(neo4j.QueryTypeReadOnly, plan, nil)
	mockDB.EXPECT().ExecuteReadQuery(gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes().DoAndReturn(
		func(_ context.Context, query string, params map[string]any) ([]*neo4j.Record, error) {
			if !strings.HasPrefix(query, "SHOW FUNCTIONS") {
				executed = true
				return []*neo4j.Record{}, nil
			}
			if showFunctionsErr != nil {
				return nil, showFunctionsErr
			}
			var records []*neo4j.Record
			for _, name := range params["names"].([]string) {
				if builtInFunctions[name] {
					records = append(records, &neo4j.Record{Keys: []string{"name"}, Values: []any{name}})
				}
			}
			return records, nil
		})
	mockDB.EXPECT().Neo4jRecordsToJSON(gomock.Any()).AnyTimes().Return("[]", nil)
	return mockDB, &executed
}

func defaultAllowlists(t *testing.T) (config.NameAllowlist, config.NameAllowlist) {
	t.Helper()
	procedures, err := config.ParseNameAllowlist(config.DefaultReadCypherAllowedProcedures)
	require.NoError(t, err)
	functions, err := config.ParseNameAllowlist(config.DefaultReadCypherAllowedFunctions)
	require.NoError(t, err)
	return procedures, functions
}

func TestReadCypherHandler_PlanGuard(t *testing.T) {
	sortOnly := node("Sort", "`apoc.cypher.runFirstColumnSingle($autostring_1, {})` ASC", node("AllNodesScan", "n"))
	sortOnly.args["Order"] = "apoc.cypher.runFirstColumnSingle($autostring_1, {}) ASC"

	tests := []struct {
		name string
		// query is the Cypher the plan was captured from, for reference.
		query           string
		plan            neo4j.Plan
		denyAll         bool
		allowProcedures string // replaces the default procedure allowlist when set
		wantBlocked     string // substring of the rejection; empty when the query must run
	}{
		{
			name:        "LOAD CSV is blocked",
			query:       `LOAD CSV FROM "http://169.254.169.254/" AS l RETURN l`,
			plan:        produce(node("LoadCSV", "l")),
			wantBlocked: "read-cypher blocked this query: LOAD CSV is not allowed",
		},
		{
			name:        "LOAD CSV in a nested CALL subquery is blocked",
			query:       `MATCH (n) CALL (n) { LOAD CSV FROM 'http://x/' + n.name AS l RETURN l } RETURN l`,
			plan:        produce(fakePlan{operator: "Apply@neo4j", args: map[string]any{}, children: []neo4j.Plan{node("AllNodesScan", "n"), node("LoadCSV", "l", node("Argument", "n"))}}),
			wantBlocked: "LOAD CSV is not allowed",
		},
		{
			name:        "apoc.load.json procedure is blocked",
			query:       `CALL apoc.load.json("http://169.254.169.254/") YIELD value RETURN value`,
			plan:        produce(node("ProcedureCall", "apoc.load.json($autostring_0) :: (value :: MAP)")),
			wantBlocked: "procedure apoc.load.json is not in the allowed procedures",
		},
		{
			name:        "CYPHER 5 apoc.load.jsonParams procedure is blocked",
			query:       `CYPHER 5 CALL apoc.load.jsonParams("http://x", {Metadata: "true"}, null) YIELD value RETURN value`,
			plan:        produce(node("ProcedureCall", "apoc.load.jsonParams($autostring_0, {Metadata: $autostring_1}, NULL) :: (value :: MAP)")),
			wantBlocked: "procedure apoc.load.jsonParams is not in the allowed procedures",
		},
		{
			name:        "apoc.cypher.runFirstColumnSingle function is blocked",
			query:       `RETURN apoc.cypher.runFirstColumnSingle("LOAD CSV FROM 'http://x' AS l RETURN l", {}) AS x`,
			plan:        produce(node("Projection", "apoc.cypher.runFirstColumnSingle($autostring_0, {}) AS x")),
			wantBlocked: "function apoc.cypher.runFirstColumnSingle is not a built-in function and is not in the allowed functions",
		},
		{
			name:        "function in an allowed procedure's filter is blocked",
			query:       `CALL db.labels() YIELD label WHERE apoc.cypher.runFirstColumnSingle('RETURN true', {}) RETURN label`,
			plan:        produce(node("Filter", "CoerceToPredicate(apoc.cypher.runFirstColumnSingle($autostring_0, {}))", node("ProcedureCall", "db.labels() :: (label :: STRING)"))),
			wantBlocked: "function apoc.cypher.runFirstColumnSingle",
		},
		{
			name:            "function in an allowed procedure's arguments is blocked",
			query:           `CALL apoc.util.sleep(toInteger(apoc.cypher.runFirstColumnSingle('RETURN 1', {})))`,
			plan:            produce(node("ProcedureCall", "apoc.util.sleep(toInteger(apoc.cypher.runFirstColumnSingle($autostring_0, {}))) :: ()")),
			allowProcedures: "apoc.util.sleep",
			wantBlocked:     "function apoc.cypher.runFirstColumnSingle",
		},
		{
			name:        "function in a dynamic label is blocked",
			query:       `MATCH (n:$(apoc.cypher.runFirstColumnSingle('RETURN "A"', {}))) RETURN n`,
			plan:        produce(node("DynamicLabelNodeLookup", "n:$all(apoc.cypher.runFirstColumnSingle($autostring_0, {}))")),
			wantBlocked: "function apoc.cypher.runFirstColumnSingle",
		},
		{
			name:        "function in a multi-line shortest path predicate is blocked",
			query:       `MATCH SHORTEST 1 (a)((x)-[r]->(y) WHERE apoc.cypher.runFirstColumnSingle('RETURN true', {})){1,3}(b) RETURN a`,
			plan:        produce(node("StatefulShortestPath(All, Trail)", "SHORTEST 1 (a) ((`x`)-[`r`]->(`y`)){1, 3} (b)\n        expanding from: a\nnon-inlined predicates: all(anon_8 IN range(0, size(r) - 1) WHERE apoc.cypher.runFirstColumnSingle($autostring_0, {}))\n", node("AllNodesScan", "a"))),
			wantBlocked: "function apoc.cypher.runFirstColumnSingle",
		},
		{
			name:        "OPTIONAL CALL of a loader is blocked",
			query:       `OPTIONAL CALL apoc.load.json('http://x') YIELD value RETURN value`,
			plan:        produce(node("Optional", "", node("ProcedureCall", "apoc.load.json($autostring_0) :: (value :: MAP)"))),
			wantBlocked: "procedure apoc.load.json",
		},
		{
			name:        "quoted labels, types, keys and parameters do not hide a call",
			query:       "MATCH (n:`L'`)-[:`R'`]->(m) RETURN $`a'` AS x, {`k'`: 1, x: apoc.cypher.runFirstColumnSingle('RETURN 1', {})} AS y, n.`p'` AS z",
			plan:        produce(node("Projection", "$`a'` AS x, {`k'`: $autoint_0, x: apoc.cypher.runFirstColumnSingle($autostring_1, {})} AS y, n.`p'` AS z", node("DirectedRelationshipTypeScan", "(n)-[:`R'`]->(m)"))),
			wantBlocked: "function apoc.cypher.runFirstColumnSingle",
		},
		{
			name:        "function only in a Sort's Order argument is blocked",
			query:       `MATCH (n) WITH n ORDER BY apoc.cypher.runFirstColumnSingle('RETURN 1', {}) RETURN n`,
			plan:        produce(sortOnly),
			wantBlocked: "function apoc.cypher.runFirstColumnSingle",
		},
		{
			name:        "aggregating APOC function is blocked",
			query:       `MATCH (n) RETURN apoc.agg.first(n) AS x`,
			plan:        produce(node("EagerAggregation", "apoc.agg.first(n) AS x", node("AllNodesScan", "n"))),
			wantBlocked: "function apoc.agg.first",
		},
		{
			name:        "custom namespaced function is blocked",
			query:       `RETURN custom.fetch($u) AS x`,
			plan:        produce(node("Projection", "custom.fetch($u) AS x")),
			wantBlocked: "function custom.fetch",
		},
		{
			name:        "backtick-quoted function name is blocked",
			query:       "RETURN `apoc`.`cypher`.`runFirstColumnSingle`('RETURN 1', {}) AS x",
			plan:        produce(node("Projection", "`apoc`.`cypher`.`runFirstColumnSingle`($autostring_0, {}) AS x")),
			wantBlocked: "function apoc.cypher.runFirstColumnSingle",
		},
		{
			name:        "quote inside a backtick alias does not hide a call",
			query:       "RETURN 1 AS `a'`, apoc.cypher.runFirstColumnSingle('RETURN 1', {}) AS `b'`",
			plan:        produce(node("Projection", "$autoint_0 AS `a'`, apoc.cypher.runFirstColumnSingle($autostring_1, {}) AS `b'`")),
			wantBlocked: "function apoc.cypher.runFirstColumnSingle",
		},
		{
			name:        "escaped backtick and quote inside an alias do not hide a call",
			query:       "RETURN 1 AS `a``\"b`, apoc.cypher.runFirstColumnSingle('RETURN 1', {}) AS `c\"`",
			plan:        produce(node("Projection", "$autoint_0 AS `a``\"b`, apoc.cypher.runFirstColumnSingle($autostring_1, {}) AS `c\"`")),
			wantBlocked: "function apoc.cypher.runFirstColumnSingle",
		},
		{
			name:        "call after a literal that was not parameterized is blocked",
			query:       `MATCH (n) RETURN n LIMIT apoc.cypher.runFirstColumnSingle('RETURN 1', {})`,
			plan:        produce(node("Limit", `apoc.cypher.runFirstColumnSingle("RETURN 1", {})`, node("AllNodesScan", "n"))),
			wantBlocked: "function apoc.cypher.runFirstColumnSingle",
		},
		{
			name:        "empty allowlists block APOC functions",
			query:       `RETURN apoc.convert.fromJsonMap('{"a":1}') AS m`,
			plan:        produce(node("Projection", "apoc.convert.fromJsonMap($autostring_0) AS m")),
			denyAll:     true,
			wantBlocked: "function apoc.convert.fromJsonMap",
		},
		{
			name:        "empty allowlists block schema procedures",
			query:       `CALL db.labels()`,
			plan:        produce(node("ProcedureCall", "db.labels() :: (label :: STRING)")),
			denyAll:     true,
			wantBlocked: "procedure db.labels",
		},
		// A subquery expression nested in a list comprehension, quantifier, reduce() or CASE has no operators
		// of its own; Neo4j prints it as text in the argument (plans captured from 2026.10.1 and 5.24.2).
		{
			name:        "LOAD CSV in a COLLECT subquery in a list comprehension is blocked",
			query:       `RETURN [x IN [1] | COLLECT { LOAD CSV FROM 'http://localhost:7474/' AS l RETURN l }] AS c`,
			plan:        produce(node("Projection", `[x IN $autolist_0 | COLLECT {   LOAD CSV FROM "http://localhost:7474/" AS l   RETURN l AS l }] AS c`)),
			wantBlocked: "LOAD CSV is not allowed",
		},
		{
			name:        "LOAD CSV in an EXISTS subquery in all() is blocked",
			query:       `RETURN all(x IN [1] WHERE EXISTS { LOAD CSV FROM 'http://localhost:7474/' AS l RETURN l }) AS c`,
			plan:        produce(node("Projection", `all(x IN $autolist_0 WHERE EXISTS {   LOAD CSV FROM "http://localhost:7474/" AS l   RETURN l AS l }) AS c`)),
			wantBlocked: "LOAD CSV is not allowed",
		},
		{
			name:        "LOAD CSV in a COUNT subquery in reduce() is blocked (Neo4j 5 spacing)",
			query:       `RETURN reduce(a = 0, x IN [1] | a + COUNT { LOAD CSV FROM 'http://localhost:7474/' AS l RETURN l }) AS c`,
			plan:        produce(node("Projection", `reduce(a = $autoint_0, x IN $autolist_1 | a + COUNT { LOAD CSV FROM "http://localhost:7474/" AS l RETURN l AS l }) AS c`)),
			wantBlocked: "LOAD CSV is not allowed",
		},
		{
			// Synthetic: the captured CASE plan breaks lines around CASE/END; this one also splits LOAD and CSV.
			name:        "LOAD CSV split across lines in a CASE is blocked",
			query:       `RETURN CASE WHEN true THEN COLLECT { LOAD CSV FROM 'http://localhost:7474/' AS l RETURN l } END AS c`,
			plan:        produce(node("Projection", "CASE\n  WHEN true THEN COLLECT {   LOAD\nCSV FROM \"http://localhost:7474/\" AS l   RETURN l AS l }\nEND AS c")),
			wantBlocked: "LOAD CSV is not allowed",
		},
		{
			name:        "LOAD CSV after an escaped URL literal is blocked",
			query:       `RETURN [x IN [1] | COLLECT { LOAD CSV FROM 'http://h/?a=\'"\\' AS l RETURN l }] AS c, [x IN [1] | COLLECT { LOAD CSV FROM 'http://h/' AS k RETURN k }] AS d`,
			plan:        produce(node("Projection", `[x IN $autolist_0 | COLLECT {   LOAD CSV FROM "http://h/?a='\"\\" AS l   RETURN l AS l }] AS c, [x IN $autolist_1 | COLLECT {   LOAD CSV FROM "http://h/" AS k   RETURN k AS k }] AS d`)),
			wantBlocked: "LOAD CSV is not allowed",
		},
		{
			name:        "LOAD CSV in an ORDER BY list comprehension is blocked",
			query:       `UNWIND [1] AS y RETURN y ORDER BY [x IN [1] | COUNT { LOAD CSV FROM 'http://localhost:7474/' AS l RETURN l }]`,
			plan:        produce(node("Projection", "[x IN $autolist_1 | COUNT {   LOAD CSV FROM \"http://localhost:7474/\" AS l   RETURN l AS l }] AS `[x IN $autolist_1 | anon_1]`")),
			wantBlocked: "LOAD CSV is not allowed",
		},
		{
			name:        "procedure call in a subquery in a list comprehension is checked against the procedure allowlist",
			query:       `RETURN [x IN [1] | COLLECT { CALL apoc.coll.partition([1,2,3], 2) YIELD value RETURN value }] AS c`,
			plan:        produce(node("Projection", "[x IN $autolist_2 | COLLECT {   CALL apoc.coll.partition($`autolist_0`, $`autoint_1`)     YIELD value   RETURN value AS value }] AS c")),
			wantBlocked: "procedure apoc.coll.partition is not in the allowed procedures",
		},
		{
			// Neo4j 5.24.2 prints the alias `a'` unquoted ("Variable(a')"), which a lexer reads as the start of a string.
			name:        "LOAD CSV between Neo4j 5 procedure calls with quoted aliases is blocked",
			query:       "RETURN [x IN [1] | COLLECT { CALL db.labels() YIELD label AS `a'` RETURN 1 AS v }] AS c, [x IN [1] | COLLECT { LOAD CSV FROM 'http://localhost:7474/' AS l RETURN l }] AS d, [x IN [1] | COLLECT { CALL db.labels() YIELD label AS `z'` RETURN 1 AS w }] AS e",
			plan:        produce(node("Projection", "[x IN $autolist_1 | COLLECT { ResolvedCall(db.labels() :: label :: STRING,ArraySeq(),ArraySeq(ProcedureResultItem(Some(ProcedureOutput(label)),Variable(a'))),true,true,false,false) RETURN $`autoint_0` AS v }] AS c, [x IN $autolist_2 | COLLECT { LOAD CSV FROM \"http://localhost:7474/\" AS l RETURN l AS l }] AS d, [x IN $autolist_4 | COLLECT { ResolvedCall(db.labels() :: label :: STRING,ArraySeq(),ArraySeq(ProcedureResultItem(Some(ProcedureOutput(label)),Variable(z'))),true,true,false,false) RETURN $`autoint_3` AS w }] AS e")),
			wantBlocked: "LOAD CSV is not allowed",
		},
		{
			name:        "SHOW in a subquery in a list comprehension is blocked",
			query:       `RETURN [x IN [1] | COLLECT { SHOW SETTINGS YIELD name RETURN name }] AS c`,
			plan:        produce(node("Projection", `[x IN $autolist_0 | COLLECT {   SHOW SETTINGS   YIELD name   RETURN name AS name }] AS c`)),
			wantBlocked: "SHOW commands are not allowed",
		},
		{
			name:        "SHOW SETTINGS is blocked",
			query:       `SHOW SETTINGS YIELD name RETURN name`,
			plan:        produce(node("ShowSettings", "allSettings, columns(name)")),
			wantBlocked: "SHOW commands are not allowed",
		},
		{
			name:        "SHOW FUNCTIONS under a filter is blocked",
			query:       `SHOW FUNCTIONS YIELD name, isBuiltIn WHERE isBuiltIn RETURN name`,
			plan:        produce(node("Filter", "isBuiltIn", node("ShowFunctions", "allFunctions, columns(name, isBuiltIn)"))),
			wantBlocked: "SHOW commands are not allowed",
		},
		// Plans below as Neo4j 2026.10.1 reports them (5.24.2 rejects the nested form as a syntax error);
		// EXPLAIN gives query type "r" for all of them on both versions.
		{
			name:        "TERMINATE TRANSACTIONS is blocked",
			query:       `TERMINATE TRANSACTIONS 'neo4j-transaction-1'`,
			plan:        produce(node("TerminateTransactions", "defaultColumns, transactions($autostring_0)")),
			wantBlocked: "TERMINATE commands are not allowed",
		},
		{
			// The real plan also has a ShowTransactions child, left out so the Terminate check is what blocks.
			name:        "TERMINATE TRANSACTIONS under an Apply is blocked",
			query:       `SHOW TRANSACTIONS YIELD transactionId AS t TERMINATE TRANSACTIONS t YIELD message RETURN message`,
			plan:        produce(node("Apply", "", node("TerminateTransactions", "columns(message), transactions(t)"))),
			wantBlocked: "TERMINATE commands are not allowed",
		},
		{
			name:        "TERMINATE in a subquery in a list comprehension is blocked",
			query:       `RETURN [x IN [1] | COUNT { TERMINATE TRANSACTION 'neo4j-transaction-1' YIELD message RETURN message }] AS c`,
			plan:        produce(node("Projection", "[x IN $autolist_1 | COUNT {   TERMINATE TRANSACTIONS $`autostring_0`   YIELD message   RETURN message AS message }] AS c")),
			wantBlocked: "TERMINATE commands are not allowed",
		},
		{
			name:  "variable named terminate runs",
			query: `WITH 1 AS terminate RETURN [x IN [1] | terminate + x] AS c, terminate AS t`,
			plan:  produce(node("Projection", "[x IN $autolist_1 | terminate + x] AS c, terminate AS t, `TERMINATE` AS `TRANSACTIONS`", node("Projection", "$autoint_0 AS terminate"))),
		},
		{
			name:  "allowed procedure in a subquery in a list comprehension runs",
			query: `RETURN [x IN [1] | COLLECT { CALL db.labels() YIELD label RETURN label }] AS c`,
			plan:  produce(node("Projection", `[x IN $autolist_0 | COLLECT {   CALL db.labels()     YIELD label   RETURN label AS label }] AS c`)),
		},
		{
			name:  "EXISTS subquery with a MATCH in a list comprehension runs",
			query: `MATCH (n) RETURN [x IN [n] | EXISTS { MATCH (x)-->(m) WHERE m.x = 1 }] AS c`,
			plan:  produce(node("Projection", "[x IN [n] | EXISTS {   MATCH (x)-[`anon_0`]->(m)     WHERE m.x IN [$`autoint_0`] }] AS c", node("AllNodesScan", "n"))),
		},
		{
			name:  "variables named call, load, csv and show run",
			query: `WITH 1 AS call, 2 AS load, 3 AS csv, 4 AS show RETURN [x IN [1] | call + load + csv] AS c, show AS s`,
			plan:  produce(node("Projection", "[x IN $autolist_4 | (call + load) + csv] AS c, show AS s, call AS t, load AS u", node("Projection", "$autoint_0 AS call, $autoint_1 AS load, $autoint_2 AS csv, $autoint_3 AS show"))),
		},
		{
			name:  "look-alike keywords in literals and quoted names run",
			query: "RETURN 'LOAD CSV' AS a, n.`SHOW SETTINGS` AS `CALL apoc.load.json(`",
			plan:  produce(node("Projection", "$autostring_0 AS a, 'SHOW SETTINGS' AS b, n.`SHOW SETTINGS` AS `CALL apoc.load.json(`, `LOAD` AS `CSV`, `CALL` AS c, `SHOW` AS d")),
		},
		{
			// LOAD CSV is matched in quoted text too, as a backstop to the lexer; this is the cost.
			name:        "quoted name spelling LOAD CSV is blocked",
			query:       "MATCH (n) RETURN n.`load csv` AS x",
			plan:        produce(node("Projection", "n.`load csv` AS x", node("AllNodesScan", "n"))),
			wantBlocked: "LOAD CSV is not allowed",
		},
		{
			name:  "plain MATCH runs",
			query: `MATCH (n:Person) WHERE n.name = 'x' RETURN n`,
			plan:  simplePlan(),
		},
		{
			name:  "apoc.convert.fromJsonMap runs",
			query: `RETURN apoc.convert.fromJsonMap('{"a":1}') AS m`,
			plan:  produce(node("Projection", "apoc.convert.fromJsonMap($autostring_0) AS m")),
		},
		{
			name:  "db.labels runs",
			query: `CALL db.labels() YIELD label RETURN label`,
			plan:  produce(node("ProcedureCall", "db.labels() :: (label :: STRING)")),
		},
		{
			name:  "procedure in an allowed namespace runs",
			query: `CALL db.schema.visualization()`,
			plan:  produce(node("ProcedureCall", "db.schema.visualization() :: (nodes :: LIST<NODE>, relationships :: LIST<RELATIONSHIP>)")),
		},
		{
			name:  "built-in namespaced functions run whatever their case",
			query: `RETURN POINT.DISTANCE(point({x:1}), point({x:2})) AS d, datetime.fromEpoch(1, 0) AS e, coll.sort([2,1]) AS s`,
			plan:  produce(node("Projection", "POINT.DISTANCE(point({x: $autoint_0}), point({x: $autoint_1})) AS d, datetime.fromEpoch($autoint_2, $autoint_3) AS e, coll.sort($autolist_4) AS s")),
		},
		{
			name:  "look-alike string literal does not block",
			query: `RETURN 'apoc.load.json(' AS s, /* apoc.load.json( */ 1 AS n`,
			plan:  produce(node("Projection", "$autostring_0 AS s, $autoint_1 AS n")),
		},
		{
			name:  "look-alike text in an unparameterized literal does not block",
			query: `RETURN "apoc.load.json(" AS s`,
			plan:  produce(node("Projection", `"apoc.load.json(\"x\")" AS s, 'apoc.cypher.run(' AS t`)),
		},
		{
			name:  "look-alike backtick-quoted property and alias do not block",
			query: "MATCH (n) RETURN n.`apoc.load.json(` AS `apoc.cypher.run(`",
			plan:  produce(node("Projection", "n.`apoc.load.json(` AS `apoc.cypher.run(`", node("AllNodesScan", "n"))),
		},
		{
			name:  "index seek details with label parentheses run",
			query: `MATCH (n:Probe) WHERE n.name = $p RETURN n`,
			plan:  produce(node("NodeIndexSeek", "RANGE INDEX n:Probe(name) WHERE name = $p, cache[n.name]")),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockDB, executed := fakeDB(t, tt.plan, nil)
			deps := &tools.ToolDependencies{DBService: mockDB, AnalyticsService: analytics.NewMockService(gomock.NewController(t))}
			if !tt.denyAll {
				deps.ReadCypherAllowedProcedures, deps.ReadCypherAllowedFunctions = defaultAllowlists(t)
			}
			if tt.allowProcedures != "" {
				var err error
				deps.ReadCypherAllowedProcedures, err = config.ParseNameAllowlist(tt.allowProcedures)
				require.NoError(t, err)
			}

			result, _, err := cypher.ReadCypherHandler(deps)(context.Background(), &mcp.CallToolRequest{}, cypher.ReadCypherInput{Query: "QUERY"})
			require.NoError(t, err)
			require.NotNil(t, result)

			if tt.wantBlocked == "" {
				require.False(t, result.IsError, "expected the query to run, got %s", resultText(t, result))
				assert.True(t, *executed, "the query should have been executed")
				return
			}
			require.True(t, result.IsError, "expected the query to be blocked")
			assert.Contains(t, resultText(t, result), tt.wantBlocked)
			assert.False(t, *executed, "a blocked query must not be executed")
		})
	}
}

func TestReadCypherHandler_PlanGuardFailsClosed(t *testing.T) {
	tests := []struct {
		name             string
		plan             neo4j.Plan
		showFunctionsErr error
		wantError        string
	}{
		{name: "no plan", plan: nil, wantError: "no execution plan returned"},
		{name: "procedure call without details", plan: produce(fakePlan{operator: "ProcedureCall@neo4j", args: map[string]any{}}), wantError: "procedure call without details"},
		{name: "unreadable procedure details", plan: produce(node("ProcedureCall", ":: (value :: MAP)")), wantError: "unexpected procedure details"},
		{name: "unterminated string in details", plan: produce(node("Projection", `"apoc.load.json(`)), wantError: "unterminated quoted text"},
		{name: "unterminated backtick in details", plan: produce(node("Projection", "`apoc.load.json(")), wantError: "unterminated quoted text"},
		// Neo4j 5.24.2 plans of procedure calls inside a subquery in a list comprehension.
		{
			name:      "Neo4j 5 ResolvedCall of a procedure outside the allowlist",
			plan:      produce(node("Projection", "[x IN $autolist_1 | COLLECT { ResolvedCall(apoc.convert.toTree(paths :: LIST<PATH>, lowerCaseRels  =  true :: BOOLEAN, config  =  Map{} :: MAP) :: value :: MAP,ArraySeq(CoerceTo(AutoExtractedParameter(autolist_0,List<Any>,ExactSize(0)),List<Path>)),ArraySeq(ProcedureResultItem(None,Variable(value))),true,true,false,false) RETURN value AS value }] AS c")),
			wantError: "cannot be checked",
		},
		{
			name:      "Neo4j 5 ResolvedCall of an allowed procedure",
			plan:      produce(node("Projection", "[x IN $autolist_0 | COLLECT { ResolvedCall(db.labels() :: label :: STRING,ArraySeq(),ArraySeq(ProcedureResultItem(None,Variable(label))),true,true,false,false) RETURN label AS label }] AS c")),
			wantError: "cannot be checked",
		},
		{
			name:             "built-in function lookup fails",
			plan:             produce(node("Projection", "point.distance($a, $b) AS d")),
			showFunctionsErr: errors.New("permission denied"),
			wantError:        "listing built-in functions: permission denied",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockDB, executed := fakeDB(t, tt.plan, tt.showFunctionsErr)
			procedures, functions := defaultAllowlists(t)
			deps := &tools.ToolDependencies{DBService: mockDB, ReadCypherAllowedProcedures: procedures, ReadCypherAllowedFunctions: functions}

			result, _, err := cypher.ReadCypherHandler(deps)(context.Background(), &mcp.CallToolRequest{}, cypher.ReadCypherInput{Query: "QUERY"})
			require.NoError(t, err)
			require.True(t, result.IsError)
			text := resultText(t, result)
			assert.Contains(t, text, "read-cypher could not verify the query plan")
			assert.Contains(t, text, tt.wantError)
			assert.False(t, *executed, "an unverified query must not be executed")
		})
	}
}

func resultText(t *testing.T, result *mcp.CallToolResult) string {
	t.Helper()
	require.NotEmpty(t, result.Content)
	text, ok := result.Content[0].(*mcp.TextContent)
	require.True(t, ok, "expected TextContent, got %T", result.Content[0])
	return text.Text
}
