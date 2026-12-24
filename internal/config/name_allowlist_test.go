// Copyright (c) "Neo4j"
// Neo4j Sweden AB [http://neo4j.com]

package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseNameAllowlist(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		want    NameAllowlist
		wantErr string
	}{
		{name: "defaults parse", raw: DefaultReadCypherAllowedProcedures, want: NameAllowlist{"db.labels", "db.relationshipTypes", "db.propertyKeys", "db.schema.*", "dbms.components"}},
		{name: "whitespace and empty entries ignored", raw: " apoc.text.* , ,db.labels ", want: NameAllowlist{"apoc.text.*", "db.labels"}},
		{name: "empty allows nothing", raw: "", want: NameAllowlist{}},
		{name: "bare wildcard rejected", raw: "*", wantErr: `invalid entry "*"`},
		{name: "inner wildcard rejected", raw: "apoc.*.json", wantErr: `invalid entry "apoc.*.json"`},
		{name: "call syntax rejected", raw: "db.labels()", wantErr: `invalid entry "db.labels()"`},
		{name: "trailing dot rejected", raw: "apoc.", wantErr: `invalid entry "apoc."`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseNameAllowlist(tt.raw)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestNameAllowlist_Allows(t *testing.T) {
	list := NameAllowlist{"db.labels", "db.schema.*", "apoc.text.*"}
	tests := []struct {
		name string
		want bool
	}{
		{name: "db.labels", want: true},
		{name: "db.labelsX", want: false},
		{name: "db.schema.visualization", want: true},
		{name: "db.schema", want: false},
		{name: "db.schemaX.visualization", want: false},
		{name: "apoc.text.join", want: true},
		{name: "APOC.TEXT.JOIN", want: false},
		{name: "apoc.load.json", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, list.Allows(tt.name))
		})
	}
	assert.False(t, NameAllowlist(nil).Allows("db.labels"), "a nil allowlist allows nothing")
}
