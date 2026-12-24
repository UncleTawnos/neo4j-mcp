// Copyright (c) "Neo4j"
// Neo4j Sweden AB [http://neo4j.com]

//go:build integration

package integration

import (
	"context"
	"strings"
	"testing"

	"github.com/neo4j/mcp/internal/config"
	"github.com/neo4j/mcp/internal/tools/cypher"
	"github.com/neo4j/mcp/test/integration/helpers"
	"github.com/neo4j/neo4j-go-driver/v6/neo4j"
)

// TestReadCypherGuard runs real SSRF and dynamic-Cypher queries through read-cypher against a Neo4j
// with APOC and GDS unrestricted (the container runner's configuration) and checks the plan guard.
func TestReadCypherGuard(t *testing.T) {
	t.Parallel()

	newTestContext := func(t *testing.T) *helpers.TestContext {
		t.Helper()
		tc := helpers.NewTestContext(t, dbs.GetDriver())
		var err error
		if tc.Deps.ReadCypherAllowedProcedures, err = config.ParseNameAllowlist(config.DefaultReadCypherAllowedProcedures); err != nil {
			t.Fatal(err)
		}
		if tc.Deps.ReadCypherAllowedFunctions, err = config.ParseNameAllowlist(config.DefaultReadCypherAllowedFunctions); err != nil {
			t.Fatal(err)
		}
		return tc
	}

	tc := newTestContext(t)
	if _, err := tc.Service.ExecuteReadQuery(context.Background(), "RETURN apoc.version() AS v", nil); err != nil {
		t.Fatalf("APOC must be installed for these tests: %v", err)
	}
	versions, err := tc.Service.ExecuteReadQuery(context.Background(), "CALL dbms.components() YIELD versions RETURN versions[0] AS v", nil)
	if err != nil || len(versions) == 0 {
		t.Fatalf("reading the Neo4j version: %v", err)
	}
	version, _ := versions[0].AsMap()["v"].(string)
	// Neo4j 5 prints a procedure call inside a subquery expression in a form the guard cannot check.
	neo4j5 := strings.HasPrefix(version, "5.")

	t.Run("control: without the guard LOAD CSV fetches an internal URL", func(t *testing.T) {
		// Neo4j's own HTTP endpoint inside the container stands in for an internal service. Its JSON
		// discovery document is not valid CSV, so a piece of the body comes back inside the parse error
		// (a key such as "bolt_routing" or "transaction", depending on the Neo4j version).
		_, err := tc.Service.ExecuteReadQuery(context.Background(), "LOAD CSV FROM 'http://localhost:7474/' AS l RETURN l", nil)
		if err == nil || (!strings.Contains(err.Error(), "bolt") && !strings.Contains(err.Error(), "transaction")) {
			t.Fatalf("expected the unguarded LOAD CSV to fetch the discovery document, got %v", err)
		}
	})

	// txRun runs a query to completion in tx; it fails once the transaction has been terminated.
	txRun := func(tx neo4j.ExplicitTransaction) error {
		res, err := tx.Run(context.Background(), "RETURN 1", nil)
		if err != nil {
			return err
		}
		_, err = res.Consume(context.Background())
		return err
	}

	// openTx opens a transaction in its own session, tagged with metadata, and returns it with its server-side id.
	openTx := func(t *testing.T) (neo4j.ExplicitTransaction, string) {
		t.Helper()
		ctx := context.Background()
		session := (*dbs.GetDriver()).NewSession(ctx, neo4j.SessionConfig{})
		t.Cleanup(func() { _ = session.Close(ctx) })
		marker := tc.GetUniqueLabel("tx").String()
		tx, err := session.BeginTransaction(ctx, neo4j.WithTxMetadata(map[string]any{"guardTest": marker}))
		if err != nil {
			t.Fatalf("opening a transaction: %v", err)
		}
		t.Cleanup(func() { _ = tx.Close(ctx) })
		if err := txRun(tx); err != nil {
			t.Fatalf("running in the transaction: %v", err)
		}
		records, err := tc.Service.ExecuteReadQuery(ctx, "SHOW TRANSACTIONS YIELD transactionId, metaData WHERE metaData.guardTest = $m RETURN transactionId", map[string]any{"m": marker})
		if err != nil || len(records) != 1 {
			t.Fatalf("finding the transaction id: %v (%d records)", err, len(records))
		}
		id, _ := records[0].AsMap()["transactionId"].(string)
		return tx, id
	}

	t.Run("control: without the guard a read transaction terminates another session's transaction", func(t *testing.T) {
		tx, id := openTx(t)
		records, err := tc.Service.ExecuteReadQuery(context.Background(), "TERMINATE TRANSACTIONS $id YIELD message RETURN message", map[string]any{"id": id})
		if err != nil || len(records) != 1 {
			t.Fatalf("terminating %s: %v (%d records)", id, err, len(records))
		}
		if err := txRun(tx); err == nil {
			t.Fatalf("expected the transaction to be terminated (TERMINATE said %v)", records[0].AsMap()["message"])
		}
	})

	t.Run("blocks TERMINATE TRANSACTIONS and the transaction survives", func(t *testing.T) {
		tc := newTestContext(t)
		tx, id := openTx(t)
		text := helpers.GetToolError(tc, cypher.ReadCypherHandler(tc.Deps), cypher.ReadCypherInput{Query: "TERMINATE TRANSACTIONS '" + id + "'"})
		if !strings.Contains(text, "read-cypher blocked this query: TERMINATE commands are not allowed") {
			t.Fatalf("expected a TERMINATE rejection, got %q", text)
		}
		if err := txRun(tx); err != nil {
			t.Fatalf("the transaction was terminated: %v", err)
		}
	})

	blocked := []struct {
		name  string
		query string
		want  string
	}{
		{"LOAD CSV", `LOAD CSV FROM "http://localhost:7474/" AS l RETURN l`, "LOAD CSV is not allowed"},
		{"LOAD CSV in a CALL subquery", `CALL () { LOAD CSV FROM "http://localhost:7474/" AS l RETURN l } RETURN l`, "LOAD CSV is not allowed"},
		{"apoc.load.json", `CALL apoc.load.json("http://169.254.169.254/metadata/instance") YIELD value RETURN value`, "procedure apoc.load.json is not in the allowed procedures"},
		{"CYPHER 5 apoc.load.jsonParams", `CYPHER 5 CALL apoc.load.jsonParams("http://169.254.169.254/metadata/instance", {Metadata: "true"}, null) YIELD value RETURN value`, "procedure apoc.load.jsonParams is not in the allowed procedures"},
		{"apoc.cypher.run", `CALL apoc.cypher.run("LOAD CSV FROM 'http://localhost:7474/' AS l RETURN l", {}) YIELD value RETURN value`, "procedure apoc.cypher.run is not in the allowed procedures"},
		{"apoc.cypher.runFirstColumnSingle", `RETURN apoc.cypher.runFirstColumnSingle("LOAD CSV FROM 'http://localhost:7474/' AS l RETURN l", {}) AS x`, "function apoc.cypher.runFirstColumnSingle is not a built-in function"},
		{"CYPHER 5 apoc.cypher.runFirstColumnSingle", `CYPHER 5 RETURN apoc.cypher.runFirstColumnSingle("RETURN 1", {}) AS x`, "function apoc.cypher.runFirstColumnSingle is not a built-in function"},
		{"function hidden after a quote in a backtick alias", "RETURN 1 AS `a'`, apoc.cypher.runFirstColumnSingle('RETURN 1', {}) AS `b'`", "function apoc.cypher.runFirstColumnSingle"},
		{"function in ORDER BY", `MATCH (n) WITH n ORDER BY apoc.cypher.runFirstColumnSingle('RETURN 1', {}) RETURN n LIMIT 1`, "function apoc.cypher.runFirstColumnSingle"},
		{"function in a WHERE after an allowed procedure", `CALL db.labels() YIELD label WHERE apoc.cypher.runFirstColumnSingle('RETURN true', {}) RETURN label`, "function apoc.cypher.runFirstColumnSingle"},
		{"SHOW SETTINGS", `SHOW SETTINGS YIELD name RETURN name`, "SHOW commands are not allowed"},
		{"SHOW PROCEDURES", `SHOW PROCEDURES YIELD name RETURN name`, "SHOW commands are not allowed"},
		{"SHOW TRANSACTIONS", `SHOW TRANSACTIONS YIELD transactionId RETURN transactionId`, "SHOW commands are not allowed"},
		// EXPLAIN reports TERMINATE TRANSACTIONS as read-only ("r") on Neo4j 5 and 2025+.
		{"TERMINATE TRANSACTION", `TERMINATE TRANSACTION 'neo4j-transaction-1'`, "TERMINATE commands are not allowed"},
		{"TERMINATE TRANSACTIONS with a parameter", `TERMINATE TRANSACTIONS $ids`, "TERMINATE commands are not allowed"},
		{"TERMINATE TRANSACTIONS with YIELD and RETURN", `TERMINATE TRANSACTIONS 'neo4j-transaction-1' YIELD transactionId, message RETURN transactionId, message`, "TERMINATE commands are not allowed"},
		{"CYPHER 5 TERMINATE TRANSACTIONS", `CYPHER 5 TERMINATE TRANSACTIONS 'neo4j-transaction-1'`, "TERMINATE commands are not allowed"},
		// A subquery expression nested in a list comprehension, quantifier, reduce(), CASE or map projection
		// gets no operators of its own: Neo4j prints it as text in the enclosing operator's arguments.
		// Without the text scan each of these LOAD CSV shapes fetched the URL.
		{"LOAD CSV in COLLECT in a list comprehension", `RETURN [x IN [1] | COLLECT { LOAD CSV FROM 'http://localhost:7474/' AS l RETURN l }] AS c`, "LOAD CSV is not allowed"},
		{"LOAD CSV WITH HEADERS in COLLECT in a list comprehension", `RETURN [x IN [1] | COLLECT { LOAD CSV WITH HEADERS FROM 'http://localhost:7474/' AS l RETURN l }] AS c`, "LOAD CSV is not allowed"},
		{"CYPHER 5 LOAD CSV in COLLECT in a list comprehension", `CYPHER 5 RETURN [x IN [1] | COLLECT { LOAD CSV FROM 'http://localhost:7474/' AS l RETURN l }] AS c`, "LOAD CSV is not allowed"},
		{"LOAD CSV in EXISTS in a list comprehension", `RETURN [x IN [1] | EXISTS { LOAD CSV FROM 'http://localhost:7474/' AS l RETURN l }] AS c`, "LOAD CSV is not allowed"},
		{"LOAD CSV in EXISTS in all()", `RETURN all(x IN [1] WHERE EXISTS { LOAD CSV FROM 'http://localhost:7474/' AS l RETURN l }) AS c`, "LOAD CSV is not allowed"},
		{"LOAD CSV in EXISTS in any()", `RETURN any(x IN [1] WHERE EXISTS { LOAD CSV FROM 'http://localhost:7474/' AS l RETURN l }) AS c`, "LOAD CSV is not allowed"},
		{"LOAD CSV in EXISTS in none()", `RETURN none(x IN [1] WHERE EXISTS { LOAD CSV FROM 'http://localhost:7474/' AS l RETURN l }) AS c`, "LOAD CSV is not allowed"},
		{"LOAD CSV in COUNT in single()", `RETURN single(x IN [1] WHERE COUNT { LOAD CSV FROM 'http://localhost:7474/' AS l RETURN l } > 0) AS c`, "LOAD CSV is not allowed"},
		{"LOAD CSV in COUNT in reduce()", `RETURN reduce(a = 0, x IN [1] | a + COUNT { LOAD CSV FROM 'http://localhost:7474/' AS l RETURN l }) AS c`, "LOAD CSV is not allowed"},
		{"LOAD CSV in COLLECT in CASE", `RETURN CASE WHEN true THEN COLLECT { LOAD CSV FROM 'http://localhost:7474/' AS l RETURN l } END AS c`, "LOAD CSV is not allowed"},
		{"LOAD CSV in a list comprehension in ORDER BY", `UNWIND [1] AS y RETURN y ORDER BY [x IN [1] | COUNT { LOAD CSV FROM 'http://localhost:7474/' AS l RETURN l }]`, "LOAD CSV is not allowed"},
		{"LOAD CSV in all() in WITH WHERE", `UNWIND [1] AS y WITH y WHERE all(x IN [1] WHERE EXISTS { LOAD CSV FROM 'http://localhost:7474/' AS l RETURN l }) RETURN y`, "LOAD CSV is not allowed"},
		{"LOAD CSV in a list comprehension in a map projection", `WITH {a: 1} AS m RETURN m{.a, c: [x IN [1] | COLLECT { LOAD CSV FROM 'http://localhost:7474/' AS l RETURN l }]} AS c`, "LOAD CSV is not allowed"},
		{"LOAD CSV in a CALL subquery in COLLECT in a list comprehension", `RETURN [x IN [1] | COLLECT { CALL () { LOAD CSV FROM 'http://localhost:7474/' AS l RETURN l } RETURN l }] AS c`, "LOAD CSV is not allowed"},
		{"LOAD CSV after an escaped URL literal", `RETURN [x IN [1] | COLLECT { LOAD CSV FROM 'http://localhost:7474/?a=\'"\\' AS l RETURN l }] AS c, [x IN [1] | COLLECT { LOAD CSV FROM 'http://localhost:7474/' AS k RETURN k }] AS d`, "LOAD CSV is not allowed"},
		// Neo4j 5 prints the aliases unquoted ("Variable(a')"), which would mislead a lexer into skipping the LOAD CSV.
		{"LOAD CSV between procedure calls with quoted YIELD aliases", "RETURN [x IN [1] | COLLECT { CALL db.labels() YIELD label AS `a'` RETURN 1 AS v }] AS c, [x IN [1] | COLLECT { LOAD CSV FROM 'http://localhost:7474/' AS l RETURN l }] AS d, [x IN [1] | COLLECT { CALL db.labels() YIELD label AS `z'` RETURN 1 AS w }] AS e", "LOAD CSV is not allowed"},
	}
	for _, tt := range blocked {
		t.Run("blocks "+tt.name, func(t *testing.T) {
			tc := newTestContext(t)
			text := helpers.GetToolError(tc, cypher.ReadCypherHandler(tc.Deps), cypher.ReadCypherInput{Query: tt.query})
			if !strings.Contains(text, "read-cypher blocked this query") || !strings.Contains(text, tt.want) {
				t.Fatalf("expected a rejection containing %q, got %q", tt.want, text)
			}
		})
	}

	// Procedure calls printed as text were checked against the function allowlist, so procedures in apoc.coll.*
	// ran. Neo4j 2025+ prints them as "CALL name(", checked against the procedure allowlist; Neo4j 5 prints
	// "ResolvedCall(...)" with unquoted names, which the guard refuses to verify.
	nestedCalls := []struct {
		name  string
		query string
		want  string
	}{
		{"procedure in COLLECT in a list comprehension", `RETURN [x IN [1] | COLLECT { CALL apoc.coll.partition([1,2,3], 2) YIELD value RETURN value }] AS c`, "procedure apoc.coll.partition is not in the allowed procedures"},
		{"apoc.load.json in COLLECT in a list comprehension", `RETURN [x IN [1] | COLLECT { CALL apoc.load.json('http://localhost:7474/') YIELD value RETURN value }] AS c`, "procedure apoc.load.json is not in the allowed procedures"},
		{"apoc.cypher.run in COUNT in CASE", `RETURN CASE WHEN true THEN COUNT { CALL apoc.cypher.run('RETURN 1 AS x', {}) YIELD value RETURN value } END AS c`, "procedure apoc.cypher.run is not in the allowed procedures"},
	}
	for _, tt := range nestedCalls {
		t.Run("blocks "+tt.name, func(t *testing.T) {
			tc := newTestContext(t)
			text := helpers.GetToolError(tc, cypher.ReadCypherHandler(tc.Deps), cypher.ReadCypherInput{Query: tt.query})
			want := "read-cypher blocked this query: " + tt.want
			if neo4j5 {
				want = "read-cypher could not verify the query plan, so the query was not run: procedure call inside a subquery expression printed in a form that cannot be checked"
			}
			if !strings.Contains(text, want) {
				t.Fatalf("expected %q, got %q", want, text)
			}
		})
	}

	t.Run("allowed procedure in COLLECT in a list comprehension", func(t *testing.T) {
		tc := newTestContext(t)
		query := `RETURN [x IN [1] | COLLECT { CALL db.labels() YIELD label RETURN label }] AS c`
		if neo4j5 {
			text := helpers.GetToolError(tc, cypher.ReadCypherHandler(tc.Deps), cypher.ReadCypherInput{Query: query})
			if !strings.Contains(text, "cannot be checked") {
				t.Fatalf("expected Neo4j 5 to fail verification, got %q", text)
			}
			return
		}
		text := tc.ParseTextResponse(helpers.CallTool(tc, cypher.ReadCypherHandler(tc.Deps), cypher.ReadCypherInput{Query: query}))
		if !strings.Contains(text, `"c"`) {
			t.Fatalf("expected the query to run, got %s", text)
		}
	})

	// Neo4j 2025+ accepts SHOW and TERMINATE inside a subquery expression and prints a nested one as text;
	// Neo4j 5 rejects them as a syntax error. Either way the query must not run.
	for _, tt := range []struct{ query, want string }{
		{`RETURN [x IN [1] | COLLECT { SHOW SETTINGS YIELD name RETURN name }] AS c`, "SHOW"},
		{`RETURN COLLECT { SHOW SETTINGS YIELD name RETURN name } AS c`, "SHOW"},
		{`CALL () { SHOW SETTINGS YIELD name RETURN name } RETURN name`, "SHOW"},
		{`RETURN [x IN [1] | COLLECT { TERMINATE TRANSACTIONS 'neo4j-transaction-1' YIELD message RETURN message }] AS c`, "TERMINATE"},
		{`RETURN [x IN [1] | COUNT { TERMINATE TRANSACTION 'neo4j-transaction-1' YIELD message RETURN message }] AS c`, "TERMINATE"},
		{`RETURN COLLECT { TERMINATE TRANSACTIONS 'neo4j-transaction-1' YIELD message RETURN message } AS c`, "TERMINATE"},
		{`CALL () { TERMINATE TRANSACTIONS 'neo4j-transaction-1' YIELD message RETURN message } RETURN message`, "TERMINATE"},
		// The SHOW operator comes first in the plan, so SHOW is the reason given.
		{`SHOW TRANSACTIONS YIELD transactionId AS t TERMINATE TRANSACTIONS t YIELD message RETURN message`, "SHOW"},
	} {
		t.Run("blocks or Neo4j rejects "+tt.query, func(t *testing.T) {
			tc := newTestContext(t)
			text := helpers.GetToolError(tc, cypher.ReadCypherHandler(tc.Deps), cypher.ReadCypherInput{Query: tt.query})
			blocked := strings.Contains(text, "read-cypher blocked this query: "+tt.want+" commands are not allowed")
			if !blocked && !strings.Contains(text, "Neo.ClientError.Statement.SyntaxError") {
				t.Fatalf("expected a %s rejection or a Neo4j syntax error, got %q", tt.want, text)
			}
		})
	}

	t.Run("runs a normal read query", func(t *testing.T) {
		tc := newTestContext(t)
		label, err := tc.SeedNode("Person", map[string]any{"name": "Alice"})
		if err != nil {
			t.Fatalf("failed to seed data: %v", err)
		}
		res := helpers.CallTool(tc, cypher.ReadCypherHandler(tc.Deps), cypher.ReadCypherInput{
			Query:  "MATCH (p:" + label.String() + " {name: $name}) RETURN p.name AS name, 'apoc.load.json(' AS lookalike",
			Params: cypher.Params{"name": "Alice"},
		})
		var records []map[string]any
		tc.ParseJSONResponse(res, &records)
		if len(records) != 1 || records[0]["name"] != "Alice" || records[0]["lookalike"] != "apoc.load.json(" {
			t.Fatalf("unexpected records: %v", records)
		}
	})

	allowed := []struct {
		name  string
		query string
		want  string // substring of the JSON response
	}{
		{"apoc.convert.fromJsonMap", `RETURN apoc.convert.fromJsonMap('{"a":1}') AS m`, `"a": 1`},
		{"db.labels", `CALL db.labels() YIELD label RETURN count(label) AS c`, `"c"`},
		{"EXISTS subquery with a MATCH in a list comprehension", `RETURN [x IN [1] | EXISTS { MATCH (n)-->(m) WHERE m.x = 1 }] AS c`, `"c"`},
		{"COUNT subquery with a pattern", `RETURN COUNT { MATCH (n)-->() } AS c, [x IN [1] | COUNT { MATCH (n)-->() }] AS d`, `"d"`},
		{"variables named call, load, csv and show", `WITH 1 AS call, 2 AS load, 3 AS csv, 4 AS show RETURN [x IN [1] | call + load + csv + show] AS c`, `10`},
		// Needs the guard's own SHOW FUNCTIONS lookup, which runs outside the plan check.
		{"built-in namespaced functions in any case", `RETURN POINT.DISTANCE(point({x: 0, y: 0}), point({x: 3, y: 4})) AS d, duration.inDays(date('2026-01-01'), date('2026-01-03')).days AS days`, `"days": 2`},
	}
	for _, tt := range allowed {
		t.Run("runs "+tt.name, func(t *testing.T) {
			tc := newTestContext(t)
			text := tc.ParseTextResponse(helpers.CallTool(tc, cypher.ReadCypherHandler(tc.Deps), cypher.ReadCypherInput{Query: tt.query}))
			if !strings.Contains(text, tt.want) {
				t.Fatalf("expected %q in the response, got %s", tt.want, text)
			}
		})
	}
}
