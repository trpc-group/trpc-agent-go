//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package pgvector

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/knowledge/document"
	"trpc.group/trpc-go/trpc-agent-go/knowledge/searchfilter"
	"trpc.group/trpc-go/trpc-agent-go/knowledge/vectorstore"
)

// Set PGVECTOR_TEST_DSN to run against a disposable database with pgvector.
func newFilterIntegrationStore(t *testing.T, opts ...Option) (*VectorStore, context.Context) {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv("PGVECTOR_TEST_DSN"))
	if dsn == "" {
		t.Skip("set PGVECTOR_TEST_DSN to test pgvector filters")
	}
	table := fmt.Sprintf("filter_test_%d", time.Now().UnixNano())
	opts = append(opts, WithPGVectorClientDSN(dsn), WithTable(table), WithIndexDimension(3))
	vs, err := New(opts...)
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, err := vs.client.ExecContext(ctx, "DROP TABLE IF EXISTS "+table)
		require.NoError(t, vs.Close())
		require.NoError(t, err)
	})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	for i, meta := range []map[string]any{
		{"department": "HR", "year": "2025", "": "first", "topic": "policy"},
		{
			"department": "HR", "year": "2026", "topic": "policy",
			"version.2026": "v", "客户's %d": "v", strings.Repeat("k", 129): "v", "0": "v",
		},
		{"department": "IT", "year": 2026, "topic": "manual", "": nil},
		{"department": "Finance", "year": "2026", "topic": "budget"},
	} {
		id := fmt.Sprintf("doc-%d", i+1)
		err := vs.Add(ctx, &document.Document{ID: id, Name: id, Content: "company policy", Metadata: meta}, []float64{1, 0, 0})
		require.NoError(t, err)
	}
	return vs, ctx
}

func filterIDs(t *testing.T, ctx context.Context, vs *VectorStore, q *vectorstore.SearchQuery) []string {
	t.Helper()
	result, err := vs.Search(ctx, q)
	require.NoError(t, err)
	var ids []string
	for _, doc := range result.Results {
		ids = append(ids, doc.Document.ID)
	}
	return ids
}

func TestFilterSearchIntegration(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mode   vectorstore.SearchMode
		fusion HybridFusionMode
	}{
		{"filter", vectorstore.SearchModeFilter, HybridFusionWeighted},
		{"vector", vectorstore.SearchModeVector, HybridFusionWeighted},
		{"keyword", vectorstore.SearchModeKeyword, HybridFusionWeighted},
		{"weighted", vectorstore.SearchModeHybrid, HybridFusionWeighted},
		{"rrf", vectorstore.SearchModeHybrid, HybridFusionRRF},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vs, ctx := newFilterIntegrationStore(t, WithHybridFusionMode(tc.fusion))
			query := &vectorstore.SearchQuery{
				SearchMode: tc.mode,
				Query:      "policy",
				Vector:     []float64{1, 0, 0},
				Filter: &vectorstore.SearchFilter{
					IDs:      []string{"doc-1", "doc-2", "doc-3"},
					Metadata: map[string]any{"topic": "policy"},
					FilterCondition: searchfilter.And(
						searchfilter.Equal("metadata.department", "HR"),
						searchfilter.Between("metadata.year", "2026", "2027"),
					),
				},
			}
			require.Equal(t, []string{"doc-2"}, filterIDs(t, ctx, vs, query))
		})
	}
}

func TestFilterMetadataIntegration(t *testing.T) {
	for _, column := range []string{"metadata", "attrs"} {
		t.Run(column, func(t *testing.T) {
			vs, ctx := newFilterIntegrationStore(t, WithMetadataField(column))
			check := func(cond *searchfilter.UniversalFilterCondition, want ...string) {
				t.Helper()
				q := &vectorstore.SearchQuery{SearchMode: vectorstore.SearchModeFilter, Filter: &vectorstore.SearchFilter{FilterCondition: cond}}
				require.ElementsMatch(t, want, filterIDs(t, ctx, vs, q))
			}
			for _, key := range []string{"version.2026", "客户's %d", strings.Repeat("k", 129), "0"} {
				check(searchfilter.Equal("metadata."+key, "v"), "doc-2")
			}
			check(searchfilter.Equal("metadata.", "first"), "doc-1")
			check(searchfilter.Equal("metadata.missing", "v"))
			check(searchfilter.Equal("metadata.year", "2026"), "doc-2", "doc-3", "doc-4")
			check(searchfilter.GreaterThan("metadata.year", "2025"), "doc-2", "doc-3", "doc-4")
			check(searchfilter.GreaterThanOrEqual("metadata.year", "2026"), "doc-2", "doc-3", "doc-4")
			check(searchfilter.LessThan("metadata.year", "2026"), "doc-1")
			check(searchfilter.LessThanOrEqual("metadata.year", "2025"), "doc-1")
			check(searchfilter.NotEqual("metadata.department", "HR"), "doc-3", "doc-4")
			check(searchfilter.In("metadata.department", "IT", "Finance"), "doc-3", "doc-4")
			check(searchfilter.NotIn("metadata.department", "IT", "Finance"), "doc-1", "doc-2")
			check(searchfilter.Like("metadata.topic", "pol%"), "doc-1", "doc-2")
			check(searchfilter.NotLike("metadata.topic", "pol%"), "doc-3", "doc-4")
			check(searchfilter.Or(searchfilter.Equal("name", "doc-1"), searchfilter.Equal("metadata.department", "IT")), "doc-1", "doc-3")
			n, err := vs.Count(ctx, vectorstore.WithCountFilter(map[string]any{"year": 2026}))
			require.NoError(t, err)
			require.Equal(t, 1, n)
			page, err := vs.GetMetadata(ctx,
				vectorstore.WithGetMetadataIDs([]string{"doc-2", "doc-3"}),
				vectorstore.WithGetMetadataFilter(map[string]any{"department": "HR"}),
				vectorstore.WithGetMetadataLimit(1))
			require.NoError(t, err)
			require.Len(t, page, 1)
			require.Contains(t, page, "doc-2")

			update := func(key string) (int64, error) {
				return vs.UpdateByFilter(ctx, vectorstore.WithUpdateByFilterCondition(searchfilter.Equal("metadata.", "first")),
					vectorstore.WithUpdateByFilterUpdates(map[string]any{column + "." + key: "done"}))
			}
			_, err = update("")
			require.Error(t, err)
			changed, err := update("status")
			require.NoError(t, err)
			require.EqualValues(t, 1, changed)
			check(searchfilter.Equal("metadata.status", "done"), "doc-1")

			err = vs.DeleteByFilter(ctx, vectorstore.WithDeleteFilter(map[string]any{"department": "IT"}))
			require.NoError(t, err)
			check(nil, "doc-1", "doc-2", "doc-4")
		})
	}
}

func TestFilterUpdateIntegration(t *testing.T) {
	vs, ctx := newFilterIntegrationStore(t)
	hr := searchfilter.Equal("metadata.department", "HR")
	update := func(cond *searchfilter.UniversalFilterCondition) (int64, error) {
		return vs.UpdateByFilter(ctx, vectorstore.WithUpdateByFilterDocumentIDs([]string{"doc-2", "doc-3"}),
			vectorstore.WithUpdateByFilterCondition(cond), vectorstore.WithUpdateByFilterUpdates(map[string]any{"content": "revised"}))
	}
	before, _, err := vs.Get(ctx, "doc-2")
	require.NoError(t, err)
	_, err = update(searchfilter.And(hr, searchfilter.Equal("docs.year", "2026")))
	require.Error(t, err)
	after, _, err := vs.Get(ctx, "doc-2")
	require.NoError(t, err)
	require.Equal(t, before, after)
	n, err := update(searchfilter.Equal("metadata.department", "missing"))
	require.NoError(t, err)
	require.Zero(t, n)
	n, err = update(hr)
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
	for _, id := range []string{"doc-1", "doc-2", "doc-3", "doc-4"} {
		doc, _, err := vs.Get(ctx, id)
		require.NoError(t, err)
		if id == "doc-2" {
			require.Equal(t, "revised", doc.Content)
		} else {
			require.Equal(t, "company policy", doc.Content)
		}
	}
}

func TestFilterCustomColumnsIntegration(t *testing.T) {
	// Test PostgreSQL's default 63-byte boundary with an ASCII and a UTF-8 name.
	asciiName := strings.Repeat("x", 63)
	utf8Name := strings.Repeat("列", 21)
	// Read the ID, skipping six stored fields, six extra fields and three scores.
	build := func(row pgx.Row) (*vectorstore.ScoredDocument, []float64, error) {
		doc := &document.Document{}
		var unused [15]any
		dest := []any{&doc.ID}
		for i := range unused {
			dest = append(dest, &unused[i])
		}
		if err := row.Scan(dest...); err != nil {
			return nil, nil, err
		}
		return &vectorstore.ScoredDocument{Document: doc}, nil, nil
	}
	vs, ctx := newFilterIntegrationStore(t, WithNameField("title"), WithDocBuilder(build))
	_, err := vs.client.ExecContext(ctx, `ALTER TABLE `+vs.option.table+
		` ADD "Title" text, ADD 部门名称 text, ADD "rate%" text, ADD "rate%%" text,`+
		` ADD `+asciiName+` text DEFAULT 'a', ADD `+utf8Name+` text DEFAULT 'b'`)
	require.NoError(t, err)
	_, err = vs.client.ExecContext(ctx, `UPDATE `+vs.option.table+` SET "Title" = 'doc-1', 部门名称 = 'doc-3' WHERE id = 'doc-2'`)
	require.NoError(t, err)
	_, err = vs.client.ExecContext(ctx, `UPDATE `+vs.option.table+` SET "rate%" = 'yes' WHERE id = 'doc-3'`)
	require.NoError(t, err)
	_, err = vs.client.ExecContext(ctx, `UPDATE `+vs.option.table+` SET "rate%%" = 'yes' WHERE id = 'doc-4'`)
	require.NoError(t, err)
	for _, tc := range []struct{ field, value, id string }{
		{`"rate%"`, "yes", "doc-3"}, {`"rate%%"`, "yes", "doc-4"},
		{"Title", "doc-1", "doc-1"}, {`"Title"`, "doc-1", "doc-2"}, {"部门名称", "doc-3", "doc-2"},
	} {
		cond := searchfilter.Equal(tc.field, tc.value)
		q := &vectorstore.SearchQuery{SearchMode: vectorstore.SearchModeFilter, Filter: &vectorstore.SearchFilter{FilterCondition: cond}}
		require.Equal(t, []string{tc.id}, filterIDs(t, ctx, vs, q))
		n, err := vs.UpdateByFilter(ctx,
			vectorstore.WithUpdateByFilterCondition(cond),
			vectorstore.WithUpdateByFilterUpdates(map[string]any{"content": tc.field}))
		require.NoError(t, err)
		require.EqualValues(t, 1, n)
		q.Filter.FilterCondition = searchfilter.Equal("content", tc.field)
		require.Equal(t, []string{tc.id}, filterIDs(t, ctx, vs, q))
	}
	for _, tc := range []struct{ field, value string }{
		{asciiName, "a"}, {asciiName + "x", "a"}, {utf8Name, "b"}, {utf8Name + "列", "b"},
	} {
		q := &vectorstore.SearchQuery{
			SearchMode: vectorstore.SearchModeFilter,
			Filter:     &vectorstore.SearchFilter{FilterCondition: searchfilter.Equal(tc.field, tc.value)},
		}
		require.ElementsMatch(t, []string{"doc-1", "doc-2", "doc-3", "doc-4"}, filterIDs(t, ctx, vs, q))
	}
	_, err = vs.Search(ctx, &vectorstore.SearchQuery{
		SearchMode: vectorstore.SearchModeFilter,
		Filter:     &vectorstore.SearchFilter{FilterCondition: searchfilter.Equal("unknown_column", "v")},
	})
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	require.Equal(t, "42703", pgErr.Code) // undefined_column
}

// TestFilterKeywordsIntegration compares actual conversion with every keyword
// on the connected server, including words reclassified between major versions.
func TestFilterKeywordsIntegration(t *testing.T) {
	vs, ctx := newFilterIntegrationStore(t)
	err := vs.client.Query(ctx, func(rows *sql.Rows) error {
		for rows.Next() {
			var word, category string
			if err := rows.Scan(&word, &category); err != nil {
				return err
			}
			_, err := vs.filterConverter.Convert(searchfilter.Equal(strings.ToUpper(word), "v"))
			switch category {
			case "R", "T":
				require.Error(t, err, "bare keyword %q (%s)", word, category)
			case "C", "U":
				require.NoError(t, err, "column keyword %q (%s)", word, category)
			default:
				t.Fatalf("unknown PostgreSQL keyword category %q for %q", category, word)
			}
			_, err = vs.filterConverter.Convert(searchfilter.Equal(pgx.Identifier{word}.Sanitize(), "v"))
			require.NoError(t, err)
		}
		return rows.Err()
	}, "SELECT word, catcode::text FROM pg_catalog.pg_get_keywords()")
	require.NoError(t, err)

	// system_user is absent from the PG15 catalog and reserved from PG16.
	var version int
	err = vs.client.Query(ctx, func(rows *sql.Rows) error {
		if !rows.Next() {
			return sql.ErrNoRows
		}
		return rows.Scan(&version)
	}, "SHOW server_version_num")
	require.NoError(t, err)
	column := "system_user"
	if version >= 160000 {
		column = `"system_user"`
	}
	for _, tc := range []struct {
		name                 string
		opt                  Option
		field, value, wantID string
	}{
		{"bare", WithNameField(column), "system_user", "doc-2", "doc-2"},
		{"quoted", WithNameField(column), `"system_user"`, "doc-2", "doc-2"},
		{"metadata", WithMetadataField(column), "metadata.department", "IT", "doc-3"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, ctx := newFilterIntegrationStore(t, tc.opt)
			cond := searchfilter.Equal(tc.field, tc.value)
			q := &vectorstore.SearchQuery{
				SearchMode: vectorstore.SearchModeFilter,
				Filter:     &vectorstore.SearchFilter{FilterCondition: cond},
			}
			if tc.name == "bare" && version >= 160000 {
				_, err := store.Search(ctx, q)
				require.ErrorContains(t, err, "requires double quotes")
				return
			}
			require.Equal(t, []string{tc.wantID}, filterIDs(t, ctx, store, q))
			n, err := store.UpdateByFilter(ctx, vectorstore.WithUpdateByFilterCondition(cond),
				vectorstore.WithUpdateByFilterUpdates(map[string]any{"content": "updated"}))
			require.NoError(t, err)
			require.EqualValues(t, 1, n)
			q.Filter.FilterCondition = searchfilter.Equal("content", "updated")
			require.Equal(t, []string{tc.wantID}, filterIDs(t, ctx, store, q))
		})
	}
}

// TestMixedKeyRecallIntegration exercises the plan switch that can happen when
// differently distributed metadata keys share a prepared statement. The exact
// sort is independent of the approximate index and runs before it exists.
func TestMixedKeyRecallIntegration(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("PGVECTOR_TEST_DSN"))
	if dsn == "" {
		t.Skip("set PGVECTOR_TEST_DSN to test vector recall")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	conn, err := pgx.Connect(ctx, dsn)
	require.NoError(t, err)
	defer conn.Close(ctx)
	table := fmt.Sprintf("test_recall_%d", time.Now().UnixNano())
	_, err = conn.Exec(ctx, "CREATE EXTENSION IF NOT EXISTS vector")
	require.NoError(t, err)
	_, err = conn.Exec(ctx, fmt.Sprintf(sqlCreateTable, table, "id", "name", "content", "embedding", 3,
		"metadata", "created_at", "updated_at"))
	require.NoError(t, err)
	defer func() {
		cleanup, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()
		_, err := conn.Exec(cleanup, "DROP TABLE "+table)
		require.NoError(t, err)
	}()
	_, err = conn.Exec(ctx, "SELECT setseed(0.342)")
	require.NoError(t, err)
	_, err = conn.Exec(ctx, "INSERT INTO "+table+`
        SELECT n::text, n::text, 'policy', ARRAY[random(),random(),random()]::vector(3),
               jsonb_build_object('category',(n % 1000)::text,'department',(n % 10)::text), 1, 1
        FROM generate_series(1,80000) AS n`)
	require.NoError(t, err)
	_, err = conn.Exec(ctx, "CREATE INDEX ON "+table+" ((metadata ->> 'category'))")
	require.NoError(t, err)
	_, err = conn.Exec(ctx, "ANALYZE "+table)
	require.NoError(t, err)
	rows, err := conn.Query(ctx, "SELECT id FROM "+table+`
        WHERE metadata ->> 'category' = '345' ORDER BY embedding <=> '[1,0,0]'::vector LIMIT 10`)
	require.NoError(t, err)
	exact, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	require.Len(t, exact, 10)

	for _, kind := range []VectorIndexType{VectorIndexHNSW, VectorIndexIVFFlat} {
		t.Run(string(kind), func(t *testing.T) {
			for _, plan := range []string{"auto", "force_generic_plan", "force_custom_plan"} {
				t.Run(plan, func(t *testing.T) {
					// Use a separate pool per mode, including when the DSN is in keyword/value form.
					cfg, err := pgx.ParseConfig(dsn)
					require.NoError(t, err)
					cfg.RuntimeParams["plan_cache_mode"] = plan
					name := stdlib.RegisterConnConfig(cfg)
					defer stdlib.UnregisterConnConfig(name)
					vs, err := New(WithPGVectorClientDSN(name), WithIndexDimension(3), WithTable(table), WithVectorIndexType(kind))
					require.NoError(t, err)
					defer vs.Close()
					checkMixedKeyRecall(t, ctx, vs, exact)
					// SET LOCAL must expire when the search returns the connection to the pool.
					err = vs.client.Query(ctx, func(rows *sql.Rows) error {
						require.True(t, rows.Next())
						var got string
						require.NoError(t, rows.Scan(&got))
						require.Equal(t, plan, got)
						return rows.Err()
					}, "SHOW plan_cache_mode")
					require.NoError(t, err)
				})
			}
		})
		_, err = conn.Exec(ctx, "DROP INDEX IF EXISTS "+table+"_embedding_idx")
		require.NoError(t, err)
	}
}

func checkMixedKeyRecall(t *testing.T, ctx context.Context, vs *VectorStore, exact []string) {
	t.Helper()
	for _, tc := range []struct {
		name   string
		mode   vectorstore.SearchMode
		fusion HybridFusionMode
	}{
		{"vector", vectorstore.SearchModeVector, HybridFusionWeighted},
		{"rrf", vectorstore.SearchModeHybrid, HybridFusionRRF},
		{"weighted", vectorstore.SearchModeHybrid, HybridFusionWeighted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vs.option.fusionMode = tc.fusion
			// No text query: the RRF result must come from its vector branch.
			search := func(key, value string) []string {
				t.Helper()
				return filterIDs(t, ctx, vs, &vectorstore.SearchQuery{
					SearchMode: tc.mode, Vector: []float64{1, 0, 0}, Limit: 10,
					Filter: &vectorstore.SearchFilter{FilterCondition: searchfilter.Equal("metadata."+key, value)},
				})
			}
			// Warm up a non-indexed key before switching to the selective one.
			for i := 0; i < 10; i++ {
				search("department", fmt.Sprint(i))
			}
			for i := 0; i < 3; i++ {
				require.Equal(t, exact, search("category", "345"))
			}
		})
	}
}

// Earlier filters could collapse doubled percent signs or single quotes.
// Check the actual IDs because both spellings can match the same number of rows.
func TestLiteralMetadataKeyTargetsIntegration(t *testing.T) {
	vs, ctx := newFilterIntegrationStore(t)
	keys := []string{"rate%", "rate%%", "折扣.率%", "折扣.率%%", "O'Reilly", "O''Reilly"}
	for i, key := range keys {
		doc := &document.Document{ID: fmt.Sprintf("doc-%d", i+1), Content: "initial", Metadata: map[string]any{key: "yes"}}
		require.NoError(t, vs.Add(ctx, doc, []float64{1, 0, 0}))
	}
	expected := make([]string, len(keys))
	for i := range expected {
		expected[i] = "initial"
	}
	for i, key := range keys {
		t.Run(key, func(t *testing.T) {
			cond := searchfilter.Equal("metadata."+key, "yes")
			q := &vectorstore.SearchQuery{
				SearchMode: vectorstore.SearchModeFilter,
				Filter:     &vectorstore.SearchFilter{FilterCondition: cond},
			}
			require.Equal(t, []string{fmt.Sprintf("doc-%d", i+1)}, filterIDs(t, ctx, vs, q))
			n, err := vs.UpdateByFilter(ctx, vectorstore.WithUpdateByFilterCondition(cond),
				vectorstore.WithUpdateByFilterUpdates(map[string]any{"content": key}))
			require.NoError(t, err)
			require.EqualValues(t, 1, n)
			expected[i] = key
			for j, want := range expected {
				doc, _, err := vs.Get(ctx, fmt.Sprintf("doc-%d", j+1))
				require.NoError(t, err)
				require.Equal(t, want, doc.Content, "document %s", doc.ID)
			}
		})
	}
}
