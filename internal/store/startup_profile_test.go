package store

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/duckdb/duckdb-go/v2"
)

// TestStartupProfile times every startup phase against a large synthetic
// database. Opt-in: INSIGHTS_STARTUP_PROFILE=<dir> (the DB is generated there
// once and reused). Sizes: PROFILE_SPANS, PROFILE_METRICS, PROFILE_HTTP, PROFILE_USERS.
func TestStartupProfile(t *testing.T) {
	dir := os.Getenv("INSIGHTS_STARTUP_PROFILE")
	if dir == "" {
		t.Skip("set INSIGHTS_STARTUP_PROFILE=<dir> to run")
	}
	dbPath := filepath.Join(dir, "profile.db")
	t.Setenv("INSIGHTS_DB_PATH", dbPath)
	ctx := context.Background()

	timed := func(name string, fn func() error) {
		t.Helper()
		start := time.Now()
		if err := fn(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		t.Logf("%-38s %8.0f ms", name, float64(time.Since(start).Microseconds())/1000)
	}

	if _, err := os.Stat(dbPath); err != nil {
		timed("generate", func() error { return generateProfileData(ctx, dbPath) })
		if fi, err := os.Stat(dbPath); err == nil {
			t.Logf("database size %d MB", fi.Size()>>20)
		}
	}

	// Each migration step in isolation, on an already-converged database.
	connector, err := duckdb.NewConnector(dsn(dbPath), nil)
	if err != nil {
		t.Fatal(err)
	}
	db := sql.OpenDB(duckDBConnector{connector})
	timed("open + probe", func() error { _, err := db.Exec("PRAGMA database_size"); return err })
	s := &Store{db: db}
	timed("migrate: backfillAppID", func() error { return s.backfillAppID(ctx) })
	timed("migrate: backfillSpanCost", func() error { return s.backfillSpanCost(ctx) })
	timed("migrate: clearChatUsageSQL", func() error { _, err := db.Exec(clearChatUsageSQL); return err })
	timed("migrate: chatMetricNamesSQL", func() error { _, err := db.Exec(chatMetricNamesSQL); return err })
	timed("migrate: create trace_id index", func() error {
		_, err := db.Exec("CREATE INDEX IF NOT EXISTS idx_genai_spans_trace_id ON genai_spans(trace_id)")
		return err
	})
	timed("close (checkpoint)", s.Close)

	// The real startup path end to end, then what the dashboard does first.
	timed("store.New (first, may apply one-time)", func() error { s, err = New(); return err })
	timed("close", s.Close)
	timed("store.New (steady state)", func() error { s, err = New(); return err })
	defer s.Close()
	timed("DirectorySnapshot", func() error { _, _, err := s.DirectorySnapshot(ctx); return err })

	to := time.Now().UTC()
	from := to.Add(-7 * 24 * time.Hour)
	f := Filter{}
	timed("query: token summary (7d)", func() error { _, err := s.QueryTokenSummary(ctx, from, to, f); return err })
	timed("query: cost breakdown (7d)", func() error { _, err := s.QueryCostBreakdown(ctx, from, to, f); return err })
	timed("query: active users", func() error { _, err := s.QueryActiveUsers(ctx, to, f); return err })
	timed("query: token timeseries (7d)", func() error { _, err := s.QueryTokenTimeseries(ctx, from, to, "1 hour", f); return err })
	timed("query: filter options (7d)", func() error { _, err := s.QueryFilterOptions(ctx, from, to); return err })
	timed("query: top consumers (7d)", func() error { _, err := s.QueryTopConsumers(ctx, from, to, 10, f); return err })
	timed("query: cost breakdown (7d, warm)", func() error { _, err := s.QueryCostBreakdown(ctx, from, to, f); return err })

	from30 := to.Add(-30 * 24 * time.Hour)
	timed("query: new vs returning (30d, 1 day)", func() error {
		pts, err := s.QueryNewVsReturningTimeseries(ctx, from30, to, "1 day", f)
		var sum float64
		for _, p := range pts {
			sum += p.Value
		}
		t.Logf("  new vs returning: %d points, sum %.0f", len(pts), sum)
		return err
	})
	timed("query: cohort retention (14w)", func() error {
		cells, err := s.QueryCohortRetention(ctx, to, 14, f)
		var sum int64
		for _, c := range cells {
			sum += c.Active * (c.WeekOffset + 1)
		}
		t.Logf("  cohort retention: %d cells, checksum %d", len(cells), sum)
		return err
	})

	var tools int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM genai_spans WHERE tool_name IS NOT NULL`).Scan(&tools); err != nil {
		t.Fatal(err)
	}
	if tools == 0 {
		timed("generate activity spans", func() error { return generateActivitySpans(ctx, s) })
	}
	for _, days := range []int{7, 30} {
		from := to.Add(-time.Duration(days) * 24 * time.Hour)
		suffix := fmt.Sprintf(" (%dd)", days)
		timed("activity: what was used"+suffix, func() error {
			rows, err := s.QueryActivity(ctx, from, to, f)
			var sum int64
			for _, r := range rows {
				sum += r.Count*3 + r.Users*5 + r.Conversations*7 + r.ErrorCount
			}
			t.Logf("  activity: %d rows, checksum %d", len(rows), sum)
			return err
		})
		timed("activity: summary"+suffix, func() error { _, err := s.QueryActivitySummary(ctx, from, to, f); return err })
		timed("activity: plugins"+suffix, func() error { _, err := s.QueryPluginActivity(ctx, from, to, f); return err })
		timed("activity: mcp servers"+suffix, func() error { _, err := s.QueryMCPServerActivity(ctx, from, to, f); return err })
	}
}

// generateActivitySpans adds agent, skill, MCP connector and builtin tool spans
// (PROFILE_TOOL_SPANS, default 1M) spread over the same 90 days.
func generateActivitySpans(ctx context.Context, s *Store) error {
	n := envInt("PROFILE_TOOL_SPANS", 1_000_000)
	users := envInt("PROFILE_USERS", 20_000)
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO genai_spans (received_at, time, duration, trace_id, span_id, name, kind, status, app_id,
			operation_name, tool_name, agent_name, user_id, user_email, session_id, attributes,
			input_tokens, output_tokens, cost, cache_savings, input_cost, output_cost, cache_read_cost, cache_creation_cost, priced)
		SELECT ts, ts, random() * 3, 'tool-trace-' || (i // 4), 'tool-span-' || i, 'execute_tool ' || tool, 'internal',
			CASE WHEN i % 25 = 0 THEN 'error' ELSE 'ok' END, 'chat-api',
			CASE WHEN kind = 'agent' THEN 'invoke_agent' ELSE 'execute_tool' END,
			CASE WHEN kind = 'agent' THEN NULL ELSE tool END,
			CASE WHEN kind = 'agent' THEN 'Agent ' || (i % 15) END,
			'user-' || (i % $2), 'user' || (i % $2) || '@corp.test', 'sess-' || (i // 20),
			CASE kind
				WHEN 'agent' THEN json_object('wingman.telemetry.source', 'chat', 'gen_ai.agent.id', 'agent-' || (i % 15),
					'wingman.agent.kind', CASE WHEN i % 2 = 0 THEN 'configured' ELSE 'delegated' END, 'padding', repeat('x', 200))
				WHEN 'skill' THEN json_object('wingman.telemetry.source', 'chat', 'wingman.skill.id', 'skill-' || (i % 30),
					'wingman.skill.name', 'Skill ' || (i % 30), 'wingman.skill.source', 'personal',
					'wingman.plugin.id', CASE WHEN i % 3 = 0 THEN 'plugin-' || (i % 5) ELSE '' END, 'padding', repeat('x', 200))
				WHEN 'connector' THEN json_object('wingman.telemetry.source', 'chat', 'wingman.mcp.server.id', 'server-' || (i % 8),
					'wingman.mcp.server.name', 'Server ' || (i % 8), 'mcp.method.name', 'tools/call', 'mcp.tool.name', 'tool_' || (i % 40),
					'wingman.plugin.id', CASE WHEN i % 4 = 0 THEN 'plugin-' || (i % 5) ELSE '' END, 'padding', repeat('x', 200))
				ELSE json_object('wingman.telemetry.source', 'chat', 'gen_ai.tool.name', tool, 'padding', repeat('x', 200))
			END,
			0, 0, 0, 0, 0, 0, 0, 0, true
		FROM (
			SELECT i, TIMESTAMP '2026-11-26' - to_seconds(CAST(($1 - i) * (90 * 24 * 3600) // $1 AS BIGINT)) AS ts,
				['agent', 'skill', 'connector', 'connector', 'builtin'][i % 5 + 1] AS kind,
				CASE i % 5
					WHEN 1 THEN 'load_skill'
					WHEN 2 THEN 'mcp__server-' || (i % 8) || '__tool_' || (i % 40)
					WHEN 3 THEN 'mcp__server-' || (i % 8) || '__tool_' || (i % 40)
					WHEN 4 THEN ['execute_script', 'artifacts_read', 'repository_grep'][i % 3 + 1]
					ELSE 'agent'
				END AS tool
			FROM range($1) t(i)
		)`, n, users)
	return err
}

func envInt(name string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(name)); err == nil && v > 0 {
		return v
	}
	return def
}

// generateProfileData fills a fresh database with converged (already migrated)
// rows spread evenly over 90 days, with attribute JSON of realistic size.
func generateProfileData(ctx context.Context, dbPath string) error {
	s, err := New()
	if err != nil {
		return err
	}
	defer s.Close()
	spans := envInt("PROFILE_SPANS", 3_000_000)
	metrics := envInt("PROFILE_METRICS", 6_000_000)
	httpRows := envInt("PROFILE_HTTP", 2_000_000)
	users := envInt("PROFILE_USERS", 20_000)
	const span = 90 * 24 * 3600 // seconds covered

	stmts := []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO genai_spans (received_at, time, duration, trace_id, span_id, name, kind, status, app_id,
			operation_name, provider_name, request_model, response_model, user_id, user_email, session_id,
			input_tokens, output_tokens, cache_read_tokens, cache_creation_tokens, reasoning_tokens, attributes,
			cost, cache_savings, input_cost, output_cost, cache_read_cost, cache_creation_cost, priced)
		SELECT ts, ts, random() * 5, 'trace-' || (i // 3), 'span-' || i, 'chat ' || model, 'client', 'ok', app,
			'chat', provider, model, model, 'user-' || (i % $2), 'user' || (i % $2) || '@corp.test', 'sess-' || (i // 20),
			CASE WHEN chat THEN 0 ELSE 800 + i % 2000 END, CASE WHEN chat THEN 0 ELSE 200 + i % 500 END,
			CASE WHEN chat THEN 0 ELSE i % 300 END, 0, 0,
			json_object('wingman.telemetry.source', CASE WHEN chat THEN 'chat' ELSE 'gateway' END,
				'service.peer.name', app, 'gen_ai.system', provider, 'gen_ai.request.model', model,
				'user.id', 'user-' || (i % $2), 'gen_ai.request.temperature', '0.7',
				'http.route', '/v1/chat/completions', 'padding', repeat('x', 300)),
			CASE WHEN chat OR NOT priced THEN 0 ELSE 0.01 END, 0, 0, 0, 0, 0, priced
		FROM (
			SELECT i, TIMESTAMP '2026-11-26' - to_seconds(CAST(($1 - i) * $3 // $1 AS BIGINT)) AS ts,
				i % 20 = 0 AS chat, i % 50 <> 1 AS priced,
				CASE WHEN i % 50 = 1 THEN 'custom-model' ELSE ['gpt-4o', 'gpt-4o-mini', 'claude-sonnet-4'][i % 3 + 1] END AS model,
				['openai', 'openai', 'anthropic'][i % 3 + 1] AS provider,
				['chat-api', 'agent-service', 'embedding-worker'][i % 3 + 1] AS app
			FROM range($1) t(i)
		)`, []any{spans, users, span}},
		{`INSERT INTO genai_metrics (received_at, time, service_name, app_id, metric_name, operation_name,
			provider_name, request_model, token_type, enduser_id, enduser_email, count, sum, attributes)
		SELECT ts, ts, 'gateway', app, CASE WHEN chat THEN 'wingman.chat.client.token.usage' ELSE 'gen_ai.client.token.usage' END,
			'chat', 'openai', 'gpt-4o', ['input', 'output'][i % 2 + 1], 'user-' || (i % $2), 'user' || (i % $2) || '@corp.test',
			1, 100 + i % 900,
			json_object('wingman.telemetry.source', CASE WHEN chat THEN 'chat' ELSE 'gateway' END,
				'service.peer.name', app, 'gen_ai.system', 'openai', 'user.id', 'user-' || (i % $2), 'padding', repeat('x', 200))
		FROM (
			SELECT i, TIMESTAMP '2026-11-26' - to_seconds(CAST(($1 - i) * $3 // $1 AS BIGINT)) AS ts, i % 20 = 0 AS chat,
				['chat-api', 'agent-service', 'embedding-worker'][i % 3 + 1] AS app
			FROM range($1) t(i)
		)`, []any{metrics, users, span}},
		{`INSERT INTO http_metrics (received_at, time, service_name, metric_name, direction, method, route,
			status_code, app_id, user_id, user_email, count, sum, attributes)
		SELECT ts, ts, 'gateway', 'http.server.request.duration', 'server', 'POST', '/v1/chat/completions',
			CASE WHEN i % 40 = 0 THEN 500 ELSE 200 END, 'chat-api', 'user-' || (i % $2), 'user' || (i % $2) || '@corp.test',
			1, random(), json_object('service.peer.name', 'chat-api', 'user.id', 'user-' || (i % $2), 'padding', repeat('x', 150))
		FROM (SELECT i, TIMESTAMP '2026-11-26' - to_seconds(CAST(($1 - i) * $3 // $1 AS BIGINT)) AS ts FROM range($1) t(i))`,
			[]any{httpRows, users, span}},
		{`INSERT INTO directory (alias, id, name, kind, department, location, username, first_seen, last_seen, active)
		SELECT alias, 'user-' || u, 'User ' || u, 'user', 'Dept ' || (u % 40), 'City ' || (u % 12), 'user' || u, now(), now(), true
		FROM range($1) t(u), unnest(['user-' || u, 'user' || u || '@corp.test', 'u' || u, 'acct' || u]) a(alias)`,
			[]any{users}},
	}
	for _, st := range stmts {
		if _, err := s.db.ExecContext(ctx, st.sql, st.args...); err != nil {
			return err
		}
	}
	return nil
}
