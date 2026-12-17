//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package pgvector

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/knowledge/searchfilter"
	"trpc.group/trpc-go/trpc-agent-go/knowledge/vectorstore"
	"trpc.group/trpc-go/trpc-agent-go/storage/postgres"
)

func TestFilterColumnNames(t *testing.T) {
	converter := &pgVectorConverter{metadataFieldName: "attrs"}
	for _, tc := range []struct{ field, want string }{
		{"Title", `"title"`}, {`"Title"`, `"Title"`},
		{"部门名称", `"部门名称"`}, {"ÉTÉ", `"ÉtÉ"`}, {"price$usd", `"price$usd"`},
		{`"a.b"`, `"a.b"`}, {`"a""b"`, `"a""b"`}, {`"select"`, `"select"`},
		{`"rate%d"`, `"rate%d"`}, {`"metadata.name"`, `"metadata.name"`},
		{strings.Repeat("名", 22), `"` + strings.Repeat("名", 22) + `"`},
	} {
		t.Run(tc.field, func(t *testing.T) {
			filter, err := converter.Convert(searchfilter.Equal(tc.field, "v"))
			require.NoError(t, err)
			qb := newFilterQueryBuilder(defaultOptions)
			qb.addFilterCondition(filter)
			require.Equal(t, tc.want+" = $1", qb.conditions[1])
			require.Equal(t, []any{"v"}, qb.args)
		})
	}
	for _, field := range []string{
		"", " ", " name", "name ", "docs.title", "lower(name)", "1st", "a-b", "SELECT",
		`""`, `"name`, `"a"."b"`, "a\x00b", "metadata.a\x00b", "\xff", "metadata.\xff",
	} {
		got, err := converter.Convert(searchfilter.Equal(field, "v"))
		require.Error(t, err, "field %q", field)
		require.Nil(t, got)
	}
}

func TestFilterMetadataKeyParameters(t *testing.T) {
	converter := &pgVectorConverter{metadataFieldName: "attrs"}
	for _, key := range []string{
		"", "部门", "0", "metadata.topic", "version.2026", "topic-name", "client's %d", strings.Repeat("x", 129),
	} {
		got, err := converter.Convert(searchfilter.Equal("metadata."+key, "v"))
		require.NoError(t, err)
		require.Equal(t, `"attrs" ->> ($%d::text) = $%d`, got.cond)
		require.Equal(t, []any{key, "v"}, got.args)
	}
}

func TestFilterArgumentOrder(t *testing.T) {
	converter := &pgVectorConverter{metadataFieldName: "metadata"}
	filter, err := converter.Convert(searchfilter.And(
		searchfilter.NotIn("metadata.status", "new", "old"),
		searchfilter.Or(
			searchfilter.Between("metadata.year", "2024", "2026"),
			searchfilter.NotLike("metadata.topic", "internal%"),
		),
	))
	require.NoError(t, err)
	qb := newFilterQueryBuilder(defaultOptions)
	qb.addIDFilter([]string{"a", "b"})
	qb.addFilterCondition(filter)
	require.Equal(t, `(("metadata" ->> ($3::text) NOT IN ($4, $5)) AND `+
		`(("metadata" ->> ($6::text) >= $7 AND "metadata" ->> ($8::text) <= $9) OR `+
		`("metadata" ->> ($10::text) NOT LIKE $11)))`, qb.conditions[2])
	require.Equal(t, []any{"a", "b", "status", "new", "old", "year", "2024", "year", "2026", "topic", "internal%"}, qb.args)
	require.Equal(t, 12, qb.argIndex)
}

// Fail the test even if the caller ignores an unexpected database error.
type noFilterDB struct {
	postgres.Client
	t *testing.T
}

func (db noFilterDB) Query(context.Context, postgres.HandlerFunc, string, ...any) error {
	db.t.Error("unexpected query")
	return nil
}

func (db noFilterDB) ExecContext(context.Context, string, ...any) (sql.Result, error) {
	db.t.Error("unexpected write")
	return nil, sql.ErrConnDone
}

type emptyFilterConverter struct{ result *condConvertResult }

func (c emptyFilterConverter) Convert(*searchfilter.UniversalFilterCondition) (*condConvertResult, error) {
	return c.result, nil
}

func TestInvalidFilterStopsDatabaseOperations(t *testing.T) {
	vs := &VectorStore{
		client:          noFilterDB{t: t},
		option:          defaultOptions,
		filterConverter: &pgVectorConverter{metadataFieldName: "metadata"},
	}
	valid := searchfilter.Equal("metadata.department", "HR")
	check := func(cond *searchfilter.UniversalFilterCondition) {
		t.Helper()
		ctx := context.Background()
		ids := []string{"doc-1"}
		result, err := vs.Search(ctx, &vectorstore.SearchQuery{
			SearchMode: vectorstore.SearchModeFilter,
			Filter:     &vectorstore.SearchFilter{IDs: ids, FilterCondition: cond},
		})
		require.Error(t, err)
		require.Nil(t, result)
		n, err := vs.UpdateByFilter(ctx,
			vectorstore.WithUpdateByFilterDocumentIDs(ids),
			vectorstore.WithUpdateByFilterCondition(cond),
			vectorstore.WithUpdateByFilterUpdates(map[string]any{"name": "updated"}))
		require.Error(t, err)
		require.Zero(t, n)
	}
	for _, invalid := range []*searchfilter.UniversalFilterCondition{
		searchfilter.Equal("docs.name", "v"), searchfilter.In("docs.name", "v"),
		searchfilter.Like("docs.name", "v"), searchfilter.Between("docs.name", "a", "z"), nil,
	} {
		check(searchfilter.And(valid, searchfilter.Or(valid, invalid)))
	}
	vs.filterConverter = emptyFilterConverter{}
	check(valid)
	vs.filterConverter = emptyFilterConverter{result: &condConvertResult{cond: " "}}
	check(valid)
}

func TestFilterConversionPanicReturnsError(t *testing.T) {
	// Force a panic while resolving the metadata column.
	var converter *pgVectorConverter
	result, err := converter.Convert(searchfilter.Equal("metadata.department", "HR"))
	require.Error(t, err)
	require.Nil(t, result)
}

func TestFilterKeywords(t *testing.T) {
	// Binary search requires a strictly ordered list, including after regeneration.
	require.NotEmpty(t, reservedColumns)
	require.IsIncreasing(t, reservedColumns)
	for _, word := range reservedColumns {
		_, err := filterColumn(strings.ToUpper(word))
		require.Error(t, err, "bare keyword %q", word)
		quoted := `"` + word + `"`
		got, err := filterColumn(quoted)
		require.NoError(t, err)
		require.Equal(t, quoted, got)
	}
	// Both column-name (C) and unreserved (U) keywords are valid unquoted.
	for _, word := range []string{"between", "name"} {
		got, err := filterColumn(word)
		require.NoError(t, err)
		require.Equal(t, `"`+word+`"`, got)
	}
}
