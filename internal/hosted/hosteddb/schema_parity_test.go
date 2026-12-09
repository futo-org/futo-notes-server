package hosteddb_test

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"testing"

	"futo-notes-server/internal/db"
	"futo-notes-server/internal/dbtest"
	"futo-notes-server/internal/hosted/hostedtest"
)

// hostedOnly is everything the hosted track adds to a table both servers
// have: the FUTO account's region, deletion, lapse and App Store fields on
// users. Anything else that differs between a fresh hosted database and a
// fresh self-hosted one is drift. sessions has no entry: it is the same table
// on every server.
var hostedOnly = setOf(
	"users: column deletion_requested_at timestamp with time zone nullable=YES default=-",
	"users: column lapse_notified_at timestamp with time zone nullable=YES default=-",
	"users: column lapsed_at timestamp with time zone nullable=YES default=-",
	"users: column purge_at timestamp with time zone nullable=YES default=-",
	"users: column purge_notified_at timestamp with time zone nullable=YES default=-",
	"users: column purge_warned_at timestamp with time zone nullable=YES default=-",
	"users: column region_id text nullable=YES default=-",
	"users: column store_account_token uuid nullable=NO default=gen_random_uuid()",
	"users: constraint users_store_account_token_key UNIQUE (store_account_token)",
	// Postgres 18 lists NOT NULL as a named constraint; 16 does not.
	"users: constraint users_store_account_token_not_null NOT NULL store_account_token",
	"users: index CREATE INDEX idx_users_lapsed_at ON public.users USING btree (lapsed_at) WHERE (lapsed_at IS NOT NULL)",
	"users: index CREATE INDEX idx_users_purge_at ON public.users USING btree (purge_at) WHERE (purge_at IS NOT NULL)",
	"users: index CREATE UNIQUE INDEX users_store_account_token_key ON public.users USING btree (store_account_token)",
)

// selfHostedOnly is what the hosted track removes: hosted users are keyed by
// their identity provider's sub, which owns email uniqueness (hosted 001).
var selfHostedOnly = setOf(
	"users: constraint users_email_key UNIQUE (email)",
	"users: index CREATE UNIQUE INDEX users_email_key ON public.users USING btree (email)",
)

func setOf(lines ...string) map[string]bool {
	set := map[string]bool{}
	for _, line := range lines {
		set[line] = true
	}
	return set
}

// TestFreshHostedAndSelfHostedShareTheirSchema migrates one fresh database
// with the shared track (self-hosted) and another with both tracks (hosted),
// and compares every table the self-hosted one has: columns with their types,
// nullability and defaults, indexes, and constraints.
func TestFreshHostedAndSelfHostedShareTheirSchema(t *testing.T) {
	hosted := hostedtest.Postgres(t)
	selfHosted := dbtest.OpenPostgres(t, freshSibling(t, hostedtest.URL(t), "selfhosted"))

	tables := tableNames(t, selfHosted)
	if !slices.Contains(tables, "sessions") {
		t.Fatalf("self-hosted tables %v lack sessions", tables)
	}
	for _, table := range tables {
		want := describe(t, selfHosted, table)
		got := describe(t, hosted, table)
		for _, line := range got {
			if !slices.Contains(want, line) && !hostedOnly[line] {
				t.Errorf("hosted only: %s", line)
			}
		}
		for _, line := range want {
			if !slices.Contains(got, line) && !selfHostedOnly[line] {
				t.Errorf("self-hosted only: %s", line)
			}
		}
	}
}

func tableNames(t *testing.T, database *db.DB) []string {
	t.Helper()
	rows, err := database.QueryContext(t.Context(), `SELECT table_name FROM information_schema.tables
		WHERE table_schema = 'public' AND table_type = 'BASE TABLE' ORDER BY table_name`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		names = append(names, name)
	}
	return names
}

// describe lists a table's columns, indexes and constraints, one per line.
func describe(t *testing.T, database *db.DB, table string) []string {
	t.Helper()
	queries := []string{
		`SELECT 'column ' || column_name || ' ' || data_type || ' nullable=' || is_nullable ||
			' default=' || coalesce(column_default, '-')
			FROM information_schema.columns WHERE table_schema = 'public' AND table_name = $1`,
		`SELECT 'index ' || indexdef FROM pg_indexes WHERE schemaname = 'public' AND tablename = $1`,
		`SELECT 'constraint ' || conname || ' ' || pg_get_constraintdef(oid)
			FROM pg_constraint WHERE conrelid = ('public.' || $1)::regclass`,
	}
	var lines []string
	for _, query := range queries {
		rows, err := database.QueryContext(t.Context(), query, table)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				t.Fatal(err)
			}
			lines = append(lines, table+": "+line)
		}
		rows.Close()
	}
	slices.Sort(lines)
	return lines
}

// freshSibling recreates an empty database next to base's, named with suffix,
// and returns its URL.
func freshSibling(t *testing.T, base, suffix string) string {
	t.Helper()
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	name := strings.TrimPrefix(u.Path, "/") + "_" + suffix
	admin, err := sql.Open("pgx", base)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	quoted := `"` + name + `"`
	for _, stmt := range []string{`DROP DATABASE IF EXISTS ` + quoted + ` WITH (FORCE)`, `CREATE DATABASE ` + quoted} {
		if _, err := admin.ExecContext(context.Background(), stmt); err != nil {
			t.Fatal(fmt.Errorf("%s: %w", stmt, err))
		}
	}
	t.Cleanup(func() {
		admin, err := sql.Open("pgx", base)
		if err == nil {
			_, _ = admin.ExecContext(context.Background(), `DROP DATABASE IF EXISTS `+quoted+` WITH (FORCE)`)
			admin.Close()
		}
	})
	u.Path = "/" + name
	return u.String()
}
