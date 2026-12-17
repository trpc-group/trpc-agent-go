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
	"errors"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/knowledge/searchfilter"
	"trpc.group/trpc-go/trpc-agent-go/knowledge/vectorstore"
	"trpc.group/trpc-go/trpc-agent-go/storage/postgres"
)

func TestFilterColumnNames(t *testing.T) {
	converter := &pgVectorConverter{metadataFieldName: "attrs", reservedColumns: map[string]bool{"select": true}}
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
	tc := newTestClient(t)
	defer tc.Close()
	ctx := context.Background()
	tc.expectFilterKeywords()
	legacy, err := newFilterConverter(ctx, tc.client, "system_user")
	require.NoError(t, err)
	tc.mock.ExpectQuery("SELECT word FROM pg_catalog.pg_get_keywords").
		WillReturnRows(sqlmock.NewRows([]string{"word"}).AddRow("select").AddRow("join").AddRow("system_user"))
	current, err := newFilterConverter(ctx, tc.client, "system_user")
	require.NoError(t, err)
	for _, field := range []string{"SYSTEM_USER", "metadata.team"} {
		_, err = legacy.Convert(searchfilter.Equal(field, "v"))
		require.NoError(t, err)
		_, err = current.Convert(searchfilter.Equal(field, "v"))
		require.Error(t, err)
	}
	for _, c := range []*pgVectorConverter{legacy, current} {
		_, err = c.filterColumn("JOIN")
		require.Error(t, err)
		got, err := c.filterColumn(`"system_user"`)
		require.NoError(t, err)
		require.Equal(t, `"system_user"`, got)
	}
	tc.mock.ExpectQuery("SELECT word").WillReturnRows(sqlmock.NewRows([]string{"word"}))
	_, err = newFilterConverter(ctx, tc.client, "metadata")
	require.ErrorContains(t, err, "empty server keyword list")
	tc.mock.ExpectQuery("SELECT word").WillReturnError(sql.ErrConnDone)
	_, err = newFilterConverter(ctx, tc.client, "metadata")
	require.ErrorIs(t, err, sql.ErrConnDone)
	tc.AssertExpectations(t)
}

func TestVectorFilterPlanScope(t *testing.T) {
	converter := &pgVectorConverter{metadataFieldName: "attrs"}
	ordinary := searchfilter.Equal("status", "active")
	for _, cond := range []*searchfilter.UniversalFilterCondition{
		searchfilter.Equal("metadata.department", "HR"),
		searchfilter.In("metadata.department", "HR", "IT"),
		searchfilter.NotLike("metadata.topic", "test%"),
		searchfilter.Between("metadata.year", "2024", "2026"),
	} {
		qb := newVectorQueryBuilder(defaultOptions)
		filter, err := converter.Convert(searchfilter.And(ordinary, searchfilter.Or(ordinary, cond)))
		require.NoError(t, err)
		qb.addFilterCondition(filter)
		require.True(t, qb.bindsMetadataKey)
	}
	qb := newVectorQueryBuilder(defaultOptions)
	filter, err := converter.Convert(ordinary)
	require.NoError(t, err)
	qb.addFilterCondition(filter)
	qb.addMetadataFilter(map[string]any{"department": "HR"})
	require.False(t, qb.bindsMetadataKey)
}

func TestVectorFilterTransaction(t *testing.T) {
	vs, tc := newTestVectorStore(t)
	defer tc.Close()
	client := &filterClient{Client: vs.client}
	vs.client = client
	q := &vectorstore.SearchQuery{
		SearchMode: vectorstore.SearchModeVector, Vector: []float64{1, 0, 0},
		Filter: &vectorstore.SearchFilter{FilterCondition: searchfilter.Equal("metadata.department", "HR")},
	}
	tc.mock.ExpectBegin()
	tc.mock.ExpectExec("SET LOCAL plan_cache_mode = force_custom_plan").WillReturnResult(sqlmock.NewResult(0, 0))
	tc.mock.ExpectQuery("SELECT").WithArgs(sqlmock.AnyArg(), "department", "HR").
		WillReturnRows(sqlmock.NewRows([]string{"id"})).RowsWillBeClosed()
	tc.mock.ExpectCommit()
	_, err := vs.Search(context.Background(), q)
	require.NoError(t, err)
	require.Equal(t, 1, client.transactions)
	require.Zero(t, client.queries)

	tc.mock.ExpectBegin()
	tc.mock.ExpectExec("SET LOCAL").WillReturnError(sql.ErrConnDone)
	tc.mock.ExpectRollback()
	_, err = vs.Search(context.Background(), q)
	require.ErrorIs(t, err, sql.ErrConnDone)

	tc.mock.ExpectBegin()
	tc.mock.ExpectExec("SET LOCAL").WillReturnResult(sqlmock.NewResult(0, 0))
	tc.mock.ExpectQuery("SELECT").WillReturnError(context.Canceled)
	tc.mock.ExpectRollback()
	_, err = vs.Search(context.Background(), q)
	require.ErrorIs(t, err, context.Canceled)
	require.Zero(t, client.queries)

	q.Filter.FilterCondition = searchfilter.Equal("name", "HR")
	tc.mock.ExpectQuery("SELECT").WithArgs(sqlmock.AnyArg(), "HR").WillReturnRows(sqlmock.NewRows([]string{"id"}))
	_, err = vs.Search(context.Background(), q)
	require.NoError(t, err)
	require.Equal(t, 1, client.queries)
	tc.AssertExpectations(t)
}

// Track the hooks a client wrapper sees. The SELECT inside a transaction goes
// directly through sql.Tx, so it must not be counted as a Client.Query call.
type filterClient struct {
	postgres.Client
	queries, transactions int
	txErr                 error
}

func (c *filterClient) Query(ctx context.Context, handler postgres.HandlerFunc, query string, args ...any) error {
	c.queries++
	return c.Client.Query(ctx, handler, query, args...)
}

func (c *filterClient) Transaction(ctx context.Context, fn postgres.TxFunc) error {
	c.transactions++
	if c.txErr != nil {
		return c.txErr
	}
	return c.Client.Transaction(ctx, fn)
}

func TestFilterClientWithoutTransactions(t *testing.T) {
	vs, tc := newTestVectorStoreWithTSVector(t)
	defer tc.Close()
	unsupported := errors.New("transactions unsupported")
	vs.client = &filterClient{Client: vs.client, txErr: unsupported}
	key := &vectorstore.SearchFilter{FilterCondition: searchfilter.Equal("metadata.department", "HR")}
	column := &vectorstore.SearchFilter{FilterCondition: searchfilter.Equal("name", "HR")}
	mapping := &vectorstore.SearchFilter{Metadata: map[string]any{"department": "HR"}}
	for _, tt := range []struct {
		name   string
		mode   vectorstore.SearchMode
		filter *vectorstore.SearchFilter
		wantTx bool
	}{
		{"column", vectorstore.SearchModeVector, column, false},
		{"map", vectorstore.SearchModeVector, mapping, false},
		{"filter", vectorstore.SearchModeFilter, key, false},
		{"keyword", vectorstore.SearchModeKeyword, key, false},
		{"weighted", vectorstore.SearchModeHybrid, key, false},
		{"vector", vectorstore.SearchModeVector, key, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if !tt.wantTx {
				tc.mock.ExpectQuery("SELECT").WillReturnRows(sqlmock.NewRows([]string{"id"}))
			}
			result, err := vs.Search(context.Background(), &vectorstore.SearchQuery{
				SearchMode: tt.mode, Query: "policy", Vector: []float64{1, 0, 0}, Filter: tt.filter,
			})
			if tt.wantTx {
				require.ErrorIs(t, err, unsupported)
				require.Nil(t, result)
			} else {
				require.NoError(t, err)
			}
			tc.AssertExpectations(t)
		})
	}

	// The RRF text branch still uses Query, even if the vector branch fails.
	vs.option.fusionMode = HybridFusionRRF
	q := &vectorstore.SearchQuery{
		SearchMode: vectorstore.SearchModeHybrid, Query: "policy", Vector: []float64{1, 0, 0}, Filter: key,
	}
	tc.mock.ExpectQuery("SELECT").WithArgs("policy", "department", "HR").
		WillReturnRows(sqlmock.NewRows([]string{"id", "rank"}))
	_, err := vs.Search(context.Background(), q)
	require.ErrorIs(t, err, unsupported)
	tc.AssertExpectations(t)

	// With full-text disabled, hybrid search falls back to vector search.
	vs.option.enableTSVector = false
	_, err = vs.Search(context.Background(), q)
	require.ErrorIs(t, err, unsupported)
	tc.AssertExpectations(t)
}
