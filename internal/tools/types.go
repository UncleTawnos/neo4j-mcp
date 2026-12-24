// Copyright (c) "Neo4j"
// Neo4j Sweden AB [http://neo4j.com]

package tools

import (
	"github.com/neo4j/mcp/internal/analytics"
	"github.com/neo4j/mcp/internal/config"
	"github.com/neo4j/mcp/internal/database"
)

// ToolDependencies contains all dependencies needed by tools
type ToolDependencies struct {
	DBService        database.Service
	AnalyticsService analytics.Service
	SchemaSampleSize int
	// ReadCypherAllowedProcedures and ReadCypherAllowedFunctions are the read-cypher allowlists.
	// A nil list allows nothing, so a zero-value ToolDependencies is deny-by-default.
	ReadCypherAllowedProcedures config.NameAllowlist
	ReadCypherAllowedFunctions  config.NameAllowlist
}
