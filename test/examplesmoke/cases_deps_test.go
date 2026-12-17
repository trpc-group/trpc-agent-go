//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent. All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package examplesmoke

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
)

func envOrDefault(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func mysqlAddr() string {
	return envOrDefault("MYSQL_HOST", "127.0.0.1") + ":" + envOrDefault("MYSQL_PORT", "3306")
}

func mysqlDSN() string {
	user := envOrDefault("MYSQL_USER", "root")
	pass := envOrDefault("MYSQL_PASSWORD", "root")
	host := envOrDefault("MYSQL_HOST", "127.0.0.1")
	port := envOrDefault("MYSQL_PORT", "3306")
	db := envOrDefault("MYSQL_DATABASE", "trpc_agent_go")
	return fmt.Sprintf("%s:%s@tcp(%s:%s)/%s?parseTime=true&charset=utf8mb4", user, pass, host, port, db)
}

func evalMySQL(t *testing.T, f fixture) {
	requireTCPService(t, "mysql", mysqlAddr())
	prefix := "smoke_" + strings.ToLower(strings.ReplaceAll(randomSmokeToken(t, "ev"), "-", "_"))
	seedEvalMySQL(t, prefix)
	out := f.execute(
		t,
		"evaluation/mysql",
		"",
		"-dsn", mysqlDSN(),
		"-table-prefix", prefix,
		"-model", f.chat["MODEL_NAME"],
		"-runs", "1",
	)
	f.requireProxyOK(t)
	for _, want := range []string{"Evaluation completed with MySQL storage", "Overall Status: passed"} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected %q in evaluation/mysql output:\n%s", want, f.diagnostic([]byte(out)))
		}
	}
}

// evalMySQLSeedPrefix is the prefix the examplesmoke dependency setup seeds
// with the math-basic eval set, cases, and metric (see the SQL in
// examples/evaluation/mysql/README.md). The scenario runs under an isolated
// random prefix, so copy those rows before starting the example.
const evalMySQLSeedPrefix = "evaluation_example"

var evalMySQLTableSuffixes = []string{
	"evaluation_eval_sets",
	"evaluation_eval_cases",
	"evaluation_metrics",
	"evaluation_eval_set_results",
}

func seedEvalMySQL(t *testing.T, prefix string) {
	t.Helper()
	client := mysqlClientPath(t)
	var stmts []string
	for _, suffix := range evalMySQLTableSuffixes {
		src := evalMySQLSeedPrefix + "_" + suffix
		dst := prefix + "_" + suffix
		stmts = append(stmts,
			"DROP TABLE IF EXISTS `"+dst+"`",
			"CREATE TABLE `"+dst+"` LIKE `"+src+"`",
		)
		if suffix != "evaluation_eval_set_results" {
			stmts = append(stmts, "INSERT INTO `"+dst+"` SELECT * FROM `"+src+"`")
		}
	}
	// Register cleanup before running any SQL so a partial seed failure still
	// drops the temporary tables that were created.
	t.Cleanup(func() {
		var drops []string
		for _, suffix := range evalMySQLTableSuffixes {
			drops = append(drops, "DROP TABLE IF EXISTS `"+prefix+"_"+suffix+"`")
		}
		if out, err := execMySQLClient(client, strings.Join(drops, "; ")); err != nil {
			t.Logf("drop evaluation MySQL tables: %v\n%s", err, redactSensitive(string(out)))
		}
	})
	out, err := execMySQLClient(client, strings.Join(stmts, "; "))
	if err != nil {
		t.Fatalf("seed evaluation MySQL tables: %v\n%s", err, redactSensitive(string(out)))
	}
}

func mysqlClientPath(t *testing.T) string {
	t.Helper()
	var failures []string
	// The CI setup may install a runnable copy as mysql-examplesmoke when the
	// system mysql client cannot execute from its original location.
	for _, name := range []string{"mysql-examplesmoke", "mysql"} {
		path, err := exec.LookPath(name)
		if err != nil {
			continue
		}
		out, err := exec.Command(path, "--version").CombinedOutput()
		if err == nil {
			return path
		}
		failures = append(failures, fmt.Sprintf("%s: %v\n%s", path, err, out))
	}
	t.Fatalf("no runnable mysql client in PATH:\n%s", strings.Join(failures, "\n"))
	return ""
}

func execMySQLClient(client, statements string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	args := []string{
		"-h", envOrDefault("MYSQL_HOST", "127.0.0.1"),
		"-P", envOrDefault("MYSQL_PORT", "3306"),
		"-u", envOrDefault("MYSQL_USER", "root"),
		envOrDefault("MYSQL_DATABASE", "trpc_agent_go"),
		"-e", statements,
	}
	cmd := exec.CommandContext(ctx, client, args...)
	// Pass the password through the environment so it is not exposed in the
	// process list.
	var env []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "MYSQL_PWD=") {
			env = append(env, kv)
		}
	}
	cmd.Env = append(env, "MYSQL_PWD="+envOrDefault("MYSQL_PASSWORD", "root"))
	return cmd.CombinedOutput()
}

func sessionMySQL(t *testing.T, f fixture) {
	requireTCPService(t, "mysql", mysqlAddr())
	runCrossProcessSessionPersistence(t, f, "mysql", "SESSMYSQL")
}

func sessionRedis(t *testing.T, f fixture) {
	requireTCPService(t, "redis", envOrDefault("REDIS_ADDR", "127.0.0.1:6379"))
	runCrossProcessSessionPersistence(t, f, "redis", "SESSREDIS")
}

// runCrossProcessSessionPersistence writes a random token in Process A and exits,
// then starts a separate Process B attaching to the same session ID so in-memory
// fallback cannot pass.
func runCrossProcessSessionPersistence(t *testing.T, f fixture, backend, prefix string) {
	t.Helper()
	sessID := "smoke-" + strings.ToLower(randomSmokeToken(t, backend))
	token := randomSmokeToken(t, prefix)

	stdinA := "/new " + sessID + "\n" +
		"Remember the codename " + token + ". Reply with ONLY OK.\n" +
		"/exit\n"
	outA := f.execute(
		t,
		"session/simple",
		stdinA,
		"-model", f.chat["MODEL_NAME"],
		"-session", backend,
	)
	f.requireProxyOK(t)
	exCountAfterA := len(f.proxy.ChatExchanges())
	if strings.Contains(outA, "\nError:") || !strings.Contains(outA, "Current:  "+sessID) {
		t.Fatalf("process A failed to write session %s on %s:\n%s", sessID, backend, f.diagnostic([]byte(outA)))
	}

	stdinB := "/use " + sessID + "\n" +
		"What codename did I ask you to remember? Reply with ONLY the exact codename.\n" +
		"/history\n" +
		"/exit\n"
	outB := f.execute(
		t,
		"session/simple",
		stdinB,
		"-model", f.chat["MODEL_NAME"],
		"-session", backend,
	)
	f.requireProxyOK(t)
	exsB := f.proxy.ChatExchanges()[exCountAfterA:]
	if !crossProcessSessionRecalled(outB, exsB, sessID, token) {
		t.Fatalf("expected process B to reload session %s from %s and recall %s:\n%s\n%s",
			sessID, backend, token, f.diagnostic([]byte(outB)), f.proxy.Summary())
	}
}

func crossProcessSessionRecalled(outB string, exsB []recordedExchange, sessID, token string) bool {
	if !strings.Contains(outB, "Switched to session "+sessID) || len(exsB) < 2 {
		return false
	}
	hydratedFromStore := false
	for _, m := range exsB[0].Messages {
		if m.Role == "user" && strings.Contains(m.Content, token) {
			hydratedFromStore = true
			break
		}
	}
	if !hydratedFromStore {
		return false
	}
	return sessionRepliesShown(outB, exsB[0].AssistantText, exsB[len(exsB)-1].AssistantText, token)
}

func memoryRedis(t *testing.T, f fixture) {
	requireTCPService(t, "redis", envOrDefault("REDIS_ADDR", "127.0.0.1:6379"))
	token := randomSmokeToken(t, "MEMREDIS")

	// Process A writes memory to Redis and exits.
	outA := f.execute(
		t,
		"memory/simple",
		"Remember that my favorite debugging tool is "+token+". Use memory_add to save this to memory and confirm.\n/exit\n",
		"-model", f.chat["MODEL_NAME"],
		"-memory", "redis",
	)
	f.requireProxyOK(t)
	exCountAfterA := len(f.proxy.ChatExchanges())
	var added struct{ Memory string }
	if !memoryToolResult(outA, "memory_add", &added) || !strings.Contains(added.Memory, token) {
		t.Fatalf("process A failed to add memory %s to redis:\n%s", token, f.diagnostic([]byte(outA)))
	}

	// Process B starts fresh and must recall token from Redis via memory_search.
	outB := f.execute(
		t,
		"memory/simple",
		"Use memory_search to recall my favorite debugging tool. Reply with only its exact name on one line.\n/exit\n",
		"-model", f.chat["MODEL_NAME"],
		"-memory", "redis",
	)
	f.requireProxyOK(t)
	exsB := f.proxy.ChatExchanges()[exCountAfterA:]
	if !crossProcessMemoryRecalled(outB, exsB, token) {
		t.Fatalf("expected process B to recall %s from redis via memory_search:\n%s\n%s",
			token, f.diagnostic([]byte(outB)), f.proxy.Summary())
	}
}

func crossProcessMemoryRecalled(outB string, exsB []recordedExchange, token string) bool {
	if len(exsB) == 0 || !strings.Contains(strings.TrimSpace(exsB[len(exsB)-1].AssistantText), token) {
		return false
	}
	callID, ok := exchangesHaveToolRoundtripContaining(exsB, "memory_search", token)
	if !ok {
		return false
	}
	return memorySearchRecalled(outB, callID, token)
}

// exchangesHaveToolRoundtripContaining returns the ID of any matching tool call
// whose later request carries the needle, not just the first call of that tool.
func exchangesHaveToolRoundtripContaining(exs []recordedExchange, name, needle string) (string, bool) {
	for i, ex := range exs {
		if ex.Err != "" || ex.StatusCode < 200 || ex.StatusCode >= 300 {
			continue
		}
		for _, tc := range ex.ToolCalls {
			if tc.Name != name || tc.ID == "" {
				continue
			}
			for j := i + 1; j < len(exs); j++ {
				if msg, ok := findExactToolResultMessage(exs[j].Messages, tc.ID); ok && strings.Contains(msg.Content, needle) {
					return tc.ID, true
				}
			}
		}
	}
	return "", false
}

func memorySearchRecalled(out, callID, token string) bool {
	marker := "   • memory_search (ID: " + callID + ")\n"
	_, after, ok := strings.Cut(out, marker)
	if !ok {
		return false
	}
	_, raw, ok := strings.Cut(after, "\n✅ Memory tool response (ID: "+callID+"): ")
	if !ok {
		return false
	}
	line, _, _ := strings.Cut(raw, "\n")
	var recalled struct{ Results []struct{ Memory string } }
	if json.Unmarshal([]byte(line), &recalled) != nil {
		return false
	}
	for _, item := range recalled.Results {
		if strings.Contains(item.Memory, token) {
			return true
		}
	}
	return false
}

func knowledgeChroma(t *testing.T, f fixture) {
	env := map[string]string{
		"CHROMA_COLLECTION": "smoke_" + strings.ToLower(strings.ReplaceAll(randomSmokeToken(t, "chr"), "-", "_")),
	}
	out := f.executeWith(t, "knowledge/vectorstores/chroma", f.dir, env, "")
	f.requireProxyOK(t)
	if len(f.proxy.EmbeddingExchanges()) == 0 {
		t.Fatalf("expected /embeddings requests through recording proxy:\n%s", f.proxy.Summary())
	}
	if !chromaRetrieved(out) {
		t.Fatalf("expected vector hits, filtered demo document and a completed answer:\n%s", f.diagnostic([]byte(out)))
	}
}

func chromaRetrieved(out string) bool {
	if strings.Contains(out, "Event error:") {
		return false
	}
	vector, filter, ok := strings.Cut(out, "Filter search (category=chroma-demo, ")
	if !ok || !regexp.MustCompile(`Vector search \(top [1-9]\d*\):\n    - \S+ score=`).MatchString(vector) {
		return false
	}
	hits, query, ok := strings.Cut(filter, "🔍 Querying knowledge from Chroma...")
	if !ok || !strings.Contains(hits, "- chroma-demo-doc content=") {
		return false
	}
	return knowledgeSearchAnswered(query)
}

func knowledgePGVector(t *testing.T, f fixture) {
	pgAddr := envOrDefault("PGVECTOR_HOST", "127.0.0.1") + ":" + envOrDefault("PGVECTOR_PORT", "5432")
	requireTCPService(t, "postgres/pgvector", pgAddr)
	env := map[string]string{
		"PGVECTOR_TABLE": "smoke_" + strings.ToLower(strings.ReplaceAll(randomSmokeToken(t, "pgv"), "-", "_")),
	}
	out := f.executeWith(t, "knowledge/sources/file-source", f.dir, env, "", "-vectorstore", "pgvector")
	f.requireProxyOK(t)
	if len(f.proxy.EmbeddingExchanges()) == 0 {
		t.Fatalf("expected /embeddings requests through recording proxy:\n%s", f.proxy.Summary())
	}
	if !knowledgeSearchAnswered(out) {
		t.Fatalf("expected pgvector file-source response:\n%s", f.diagnostic([]byte(out)))
	}
}

func knowledgeElasticsearch(t *testing.T, f fixture) {
	env := map[string]string{
		"ELASTICSEARCH_INDEX_NAME": "smoke_" + strings.ToLower(strings.ReplaceAll(randomSmokeToken(t, "es"), "-", "_")),
	}
	out := f.executeWith(t, "knowledge/vectorstores/elasticsearch", f.dir, env, "")
	f.requireProxyOK(t)
	if len(f.proxy.EmbeddingExchanges()) == 0 {
		t.Fatalf("expected /embeddings requests through recording proxy:\n%s", f.proxy.Summary())
	}
	if !knowledgeSearchAnswered(out) {
		t.Fatalf("expected elasticsearch vectorstore response:\n%s", f.diagnostic([]byte(out)))
	}
}

func knowledgeClickHouse(t *testing.T, f fixture) {
	dsn := envOrDefault("CLICKHOUSE_DSN", "clickhouse://default:agentgo@localhost:9000/default")
	opts, err := clickhouse.ParseDSN(dsn)
	if err != nil {
		t.Fatal("invalid CLICKHOUSE_DSN")
	}
	conn, err := clickhouse.Open(opts)
	if err != nil {
		t.Fatal("could not open ClickHouse connection")
	}
	t.Cleanup(func() { _ = conn.Close() })
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := conn.Ping(ctx); err != nil {
		t.Fatalf("ClickHouse ping: %v", err)
	}
	table := "smoke_" + strings.ToLower(strings.ReplaceAll(randomSmokeToken(t, "ch"), "-", "_"))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if err := conn.Exec(ctx, "DROP TABLE IF EXISTS "+table+" SYNC"); err != nil {
			t.Errorf("clean up temporary ClickHouse table %s: %v", table, err)
		}
	})
	out := f.executeWith(t, "knowledge/vectorstores/clickhouse", f.dir, map[string]string{
		"CLICKHOUSE_DSN": dsn, "CLICKHOUSE_TABLE": table,
	}, "")
	if !strings.Contains(out, "total after async delete = 1") || !strings.Contains(out, "ClickHouse vector store verification passed.") {
		t.Fatalf("expected successful deletion in isolated table %s:\n%s", table, f.diagnostic([]byte(out)))
	}
}
