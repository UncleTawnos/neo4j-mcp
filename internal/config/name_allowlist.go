// Copyright (c) "Neo4j"
// Neo4j Sweden AB [http://neo4j.com]

package config

import (
	"fmt"
	"regexp"
	"strings"
)

const (
	// DefaultReadCypherAllowedProcedures lists the procedures read-cypher may call when
	// NEO4J_MCP_READ_CYPHER_ALLOWED_PROCEDURES is unset: schema introspection only.
	DefaultReadCypherAllowedProcedures = "db.labels,db.relationshipTypes,db.propertyKeys,db.schema.*,dbms.components"
	// DefaultReadCypherAllowedFunctions lists the non-built-in functions read-cypher may call when
	// NEO4J_MCP_READ_CYPHER_ALLOWED_FUNCTIONS is unset: APOC families that only transform values.
	DefaultReadCypherAllowedFunctions = "apoc.convert.*,apoc.coll.*,apoc.map.*,apoc.text.*,apoc.date.*"
)

// allowlistEntryPattern matches a dotted name (e.g. db.labels) with an optional trailing ".*" namespace wildcard.
var allowlistEntryPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*(\.[A-Za-z_][A-Za-z0-9_]*)*(\.\*)?$`)

// NameAllowlist is a list of fully-qualified procedure or function names.
// An entry ending in ".*" allows every name in that namespace (e.g. "db.schema.*" allows "db.schema.visualization").
// Matching is case-sensitive, as Neo4j resolves procedure and user-defined function names case-sensitively.
type NameAllowlist []string

// ParseNameAllowlist parses a comma-separated list of names. An empty string yields an empty list, which allows nothing.
func ParseNameAllowlist(raw string) (NameAllowlist, error) {
	entries := ParseCommaSeparatedString(raw)
	for _, entry := range entries {
		if !allowlistEntryPattern.MatchString(entry) {
			return nil, fmt.Errorf("invalid entry %q: expected a dotted name such as db.labels, optionally ending in .* (e.g. apoc.text.*)", entry)
		}
	}
	return NameAllowlist(entries), nil
}

// Allows reports whether name matches an entry exactly or falls inside a ".*" namespace entry.
func (l NameAllowlist) Allows(name string) bool {
	for _, entry := range l {
		if prefix, ok := strings.CutSuffix(entry, "*"); ok {
			if strings.HasPrefix(name, prefix) && len(name) > len(prefix) {
				return true
			}
		} else if name == entry {
			return true
		}
	}
	return false
}
