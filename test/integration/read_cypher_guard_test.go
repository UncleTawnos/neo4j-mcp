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

	t.Run("control: without the guard LOAD CSV fetches an internal URL", func(t *testing.T) {
		// Neo4j's own HTTP endpoint inside the container stands in for an internal service. Its JSON
		// discovery document is not valid CSV, so a piece of the body comes back inside the parse error
		// (a key such as "bolt_routing" or "transaction", depending on the Neo4j version).
		_, err := tc.Service.ExecuteReadQuery(context.Background(), "LOAD CSV FROM 'http://localhost:7474/' AS l RETURN l", nil)
		if err == nil || (!strings.Contains(err.Error(), "bolt") && !strings.Contains(err.Error(), "transaction")) {
			t.Fatalf("expected the unguarded LOAD CSV to fetch the discovery document, got %v", err)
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
