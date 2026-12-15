package runn

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/k1LoW/donegroup"
	"github.com/k1LoW/runn/testutil"
	"github.com/xo/dburl"
)

func TestDBRunner(t *testing.T) {
	tests := []struct {
		stmt string
		want map[string]any
	}{
		{
			"SELECT 1",
			map[string]any{
				"rows": []map[string]any{
					{"1": int64(1)},
				},
			},
		},
		{
			"SELECT 1;SELECT 2;",
			map[string]any{
				"rows": []map[string]any{
					{"2": int64(2)},
				},
			},
		},
		{
			`CREATE TABLE users (
          id INTEGER PRIMARY KEY AUTOINCREMENT,
          username TEXT UNIQUE NOT NULL,
          password TEXT NOT NULL,
          email TEXT UNIQUE NOT NULL,
          created NUMERIC NOT NULL,
          updated NUMERIC
        );
INSERT INTO users (username, password, email, created) VALUES ('alice', 'passw0rd', 'alice@example.com', datetime('2017-12-05'));`,
			map[string]any{
				"last_insert_id": int64(1),
				"rows_affected":  int64(1),
			},
		},
		{
			`CREATE TABLE users (
          id INTEGER PRIMARY KEY AUTOINCREMENT,
          username TEXT UNIQUE NOT NULL,
          password TEXT NOT NULL,
          email TEXT UNIQUE NOT NULL,
          created NUMERIC NOT NULL,
          updated NUMERIC
        );
INSERT INTO users (username, password, email, created) VALUES ('alice', 'passw0rd', 'alice@example.com', datetime('2017-12-05'));
SELECT COUNT(*) AS count FROM users;
`,
			map[string]any{
				"rows": []map[string]any{
					{"count": int64(1)},
				},
			},
		},
		{
			`CREATE TABLE users (
          id INTEGER PRIMARY KEY AUTOINCREMENT,
          username TEXT UNIQUE NOT NULL,
          password TEXT NOT NULL,
          email TEXT UNIQUE NOT NULL,
          created NUMERIC NOT NULL,
          updated NUMERIC,
		  info JSON
        );
INSERT INTO users (username, password, email, created, info) VALUES ('alice', 'passw0rd', 'alice@example.com', datetime('2017-12-05'), '{
	"age": 20,
	"address": {
		"city": "Tokyo",
		"country": "Japan"
	}
}');
SELECT * FROM users;
`,
			map[string]any{
				"rows": []map[string]any{
					{
						"id":       int64(1),
						"username": "alice",
						"password": "passw0rd",
						"email":    "alice@example.com",
						"created":  "2017-12-05 00:00:00",
						"updated":  nil,
						"info": map[string]any{
							"age": float64(20),
							"address": map[string]any{
								"city":    "Tokyo",
								"country": "Japan",
							},
						},
					},
				},
			},
		},
		{
			`CREATE TABLE users (
          id INTEGER PRIMARY KEY AUTOINCREMENT,
          username TEXT UNIQUE NOT NULL,
          password TEXT NOT NULL,
          email TEXT UNIQUE NOT NULL,
          created NUMERIC NOT NULL,
          updated NUMERIC,
		  info JSON
        );
INSERT INTO users (username, password, email, created, info) VALUES ('alice', 'passw0rd', 'alice@example.com', datetime('2017-12-05'), '{
	"age": 20,
	"address": {
		"city": "Tokyo",
		"country": "Japan"
	}
}') RETURNING *;
`,
			map[string]any{
				"rows": []map[string]any{
					{
						"id":       int64(1),
						"username": "alice",
						"password": "passw0rd",
						"email":    "alice@example.com",
						"created":  "2017-12-05 00:00:00",
						"updated":  nil,
						"info": map[string]any{
							"age": float64(20),
							"address": map[string]any{
								"city":    "Tokyo",
								"country": "Japan",
							},
						},
					},
				},
				"rows_affected": int64(1),
			},
		},
		{
			`CREATE TABLE users (
          id INTEGER PRIMARY KEY AUTOINCREMENT,
          username TEXT UNIQUE NOT NULL,
          password TEXT NOT NULL
        );
INSERT INTO users (username, password) VALUES ('alice', 'passw0rd');
UPDATE users SET username = 'alice_updated' WHERE username = 'alice' RETURNING *;
`,
			map[string]any{
				"rows": []map[string]any{
					{
						"id":       int64(1),
						"username": "alice_updated",
						"password": "passw0rd",
					},
				},
				"rows_affected": int64(1),
			},
		},
		{
			`CREATE TABLE users (
          id INTEGER PRIMARY KEY AUTOINCREMENT,
          username TEXT UNIQUE NOT NULL,
          password TEXT NOT NULL
        );
INSERT INTO users (username, password) VALUES ('alice', 'passw0rd');
DELETE FROM users WHERE username = 'alice' RETURNING *;
`,
			map[string]any{
				"rows": []map[string]any{
					{
						"id":       int64(1),
						"username": "alice",
						"password": "passw0rd",
					},
				},
				"rows_affected": int64(1),
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.stmt, func(t *testing.T) {
			ctx, cancel := donegroup.WithCancel(context.Background())
			t.Cleanup(cancel)
			_, dsn := testutil.SQLite(t)
			o, err := New()
			if err != nil {
				t.Fatal(err)
			}
			r, err := newDBRunner("db", dsn)
			if err != nil {
				t.Fatal(err)
			}
			s := newStep(0, "stepKey", o, nil)
			q := &dbQuery{stmt: tt.stmt}
			if err := r.run(ctx, q, s); err != nil {
				t.Error(err)
				return
			}
			sm := o.store.ToMap()
			sl, ok := sm["steps"].([]map[string]any)
			if !ok {
				t.Fatal("steps not found")
			}
			got := sl[0]
			if diff := cmp.Diff(got, tt.want, nil); diff != "" {
				t.Error(diff)
			}
		})

		t.Run(fmt.Sprintf("%s with Tx", tt.stmt), func(t *testing.T) {
			ctx, cancel := donegroup.WithCancel(context.Background())
			t.Cleanup(cancel)
			db, dsn := testutil.SQLite(t)
			o, err := New()
			if err != nil {
				t.Fatal(err)
			}
			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
			})
			r, err := newDBRunner("db", dsn)
			if err != nil {
				t.Fatal(err)
			}
			nt, err := nestTx(tx)
			if err != nil {
				t.Fatal(err)
			}
			r.client = nt
			s := newStep(0, "stepKey", o, nil)
			q := &dbQuery{stmt: tt.stmt}
			if err := r.run(ctx, q, s); err != nil {
				t.Error(err)
				return
			}
			sm := o.store.ToMap()
			sl, ok := sm["steps"].([]map[string]any)
			if !ok {
				t.Fatal("steps not found")
			}
			got := sl[0]
			if diff := cmp.Diff(got, tt.want, nil); diff != "" {
				t.Error(diff)
			}
		})
	}
}

func TestSeparateStmt(t *testing.T) {
	tests := []struct {
		stmt string
		want []string
	}{
		{
			"SELECT 1",
			[]string{"SELECT 1"},
		},
		{
			"SELECT 1;SELECT 2;",
			[]string{"SELECT 1;", "SELECT 2;"},
		},
		{
			`CREATE TABLE users (
          id INTEGER PRIMARY KEY AUTOINCREMENT,
          username TEXT UNIQUE NOT NULL,
          password TEXT NOT NULL,
          email TEXT UNIQUE NOT NULL,
          created NUMERIC NOT NULL,
          updated NUMERIC
        );
INSERT INTO users (username, password, email, created) VALUES ('alice', 'passw0rd', 'alice@example.com', datetime('2017-12-05'));`,
			[]string{
				`CREATE TABLE users (
          id INTEGER PRIMARY KEY AUTOINCREMENT,
          username TEXT UNIQUE NOT NULL,
          password TEXT NOT NULL,
          email TEXT UNIQUE NOT NULL,
          created NUMERIC NOT NULL,
          updated NUMERIC
        );`,
				"INSERT INTO users (username, password, email, created) VALUES ('alice', 'passw0rd', 'alice@example.com', datetime('2017-12-05'));",
			},
		},
		{
			`CREATE TABLE users (
          id INTEGER PRIMARY KEY AUTOINCREMENT,
          username TEXT UNIQUE NOT NULL,
          password TEXT NOT NULL,
          email TEXT UNIQUE NOT NULL,
          created NUMERIC NOT NULL,
          updated NUMERIC
        );
INSERT INTO users (username, password, email, created) VALUES ('alice', 'passw0rd', 'alice@example.com', datetime('2017-12-05'));
SELECT COUNT(*) AS count FROM users;
`,
			[]string{
				`CREATE TABLE users (
          id INTEGER PRIMARY KEY AUTOINCREMENT,
          username TEXT UNIQUE NOT NULL,
          password TEXT NOT NULL,
          email TEXT UNIQUE NOT NULL,
          created NUMERIC NOT NULL,
          updated NUMERIC
        );`,
				"INSERT INTO users (username, password, email, created) VALUES ('alice', 'passw0rd', 'alice@example.com', datetime('2017-12-05'));",
				"SELECT COUNT(*) AS count FROM users;",
			},
		},
		{
			`CREATE TABLE users (
          id INTEGER PRIMARY KEY AUTOINCREMENT,
          username TEXT UNIQUE NOT NULL,
          password TEXT NOT NULL,
          email TEXT UNIQUE NOT NULL,
          created NUMERIC NOT NULL,
          updated NUMERIC,
		  info JSON
        );
INSERT INTO users (username, password, email, created, info) VALUES ('alice', 'passw0rd', 'alice@example.com', datetime('2017-12-05'), '{
	"age": 20,
	"address": {
		"city": "Tokyo",
		"country": "Japan"
	}
}');
SELECT * FROM users;
`,
			[]string{
				`CREATE TABLE users (
          id INTEGER PRIMARY KEY AUTOINCREMENT,
          username TEXT UNIQUE NOT NULL,
          password TEXT NOT NULL,
          email TEXT UNIQUE NOT NULL,
          created NUMERIC NOT NULL,
          updated NUMERIC,
		  info JSON
        );`,
				`INSERT INTO users (username, password, email, created, info) VALUES ('alice', 'passw0rd', 'alice@example.com', datetime('2017-12-05'), '{
	"age": 20,
	"address": {
		"city": "Tokyo",
		"country": "Japan"
	}
}');`,
				"SELECT * FROM users;",
			},
		},
		{
			"SELECT 1\r",
			[]string{"SELECT 1"},
		},
		{
			"SELECT 1\n",
			[]string{"SELECT 1"},
		},
		{
			"SELECT 1;\rSELECT 2;\n",
			[]string{"SELECT 1;", "SELECT 2;"},
		},
	}
	for _, tt := range tests {
		got := separateStmt(tt.stmt)
		if diff := cmp.Diff(got, tt.want, nil); diff != "" {
			t.Error(diff)
		}
	}
}

func TestTraceStmtComment(t *testing.T) {
	tests := []struct {
		stmt string
	}{
		{
			"SELECT 1",
		},
		{
			"SELECT 1;SELECT 2;",
		},
		{
			`CREATE TABLE users (
          id INTEGER PRIMARY KEY AUTOINCREMENT,
          username TEXT UNIQUE NOT NULL,
          password TEXT NOT NULL,
          email TEXT UNIQUE NOT NULL,
          created NUMERIC NOT NULL,
          updated NUMERIC
        );
INSERT INTO users (username, password, email, created) VALUES ('alice', 'passw0rd', 'alice@example.com', datetime('2017-12-05'));`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.stmt, func(t *testing.T) {
			t.Run("runner with trace", func(t *testing.T) {
				ctx, cancel := donegroup.WithCancel(context.Background())
				t.Cleanup(cancel)
				_, dsn := testutil.SQLite(t)
				buf := new(bytes.Buffer)
				o, err := New(Capture(NewDebugger(buf)))
				if err != nil {
					t.Fatal(err)
				}
				trace := true
				r, err := newDBRunner("db", dsn)
				if err != nil {
					t.Fatal(err)
				}
				r.trace = &trace
				s := newStep(0, "stepKey", o, nil)
				q := &dbQuery{stmt: tt.stmt}
				if err := r.run(ctx, q, s); err != nil {
					t.Error(err)
					return
				}
				if !strings.Contains(buf.String(), "/* {") || !strings.Contains(buf.String(), "} */") {
					t.Errorf("trace comment not found: %s", buf.String())
				}
			})

			t.Run("query with trace", func(t *testing.T) {
				ctx, cancel := donegroup.WithCancel(context.Background())
				t.Cleanup(cancel)
				_, dsn := testutil.SQLite(t)
				buf := new(bytes.Buffer)
				o, err := New(Capture(NewDebugger(buf)))
				if err != nil {
					t.Fatal(err)
				}
				r, err := newDBRunner("db", dsn)
				if err != nil {
					t.Fatal(err)
				}
				trace := true
				s := newStep(0, "stepKey", o, nil)
				q := &dbQuery{stmt: tt.stmt, trace: &trace}
				if err := r.run(ctx, q, s); err != nil {
					t.Error(err)
					return
				}
				if !strings.Contains(buf.String(), "/* {") || !strings.Contains(buf.String(), "} */") {
					t.Errorf("trace comment not found: %s", buf.String())
				}
			})
		})
	}
}

func TestIsSELECTStmt(t *testing.T) {
	tests := []struct {
		in   string
		want bool
	}{
		{"SELECT 1", true},
		{`
SELECT 1
`, true},
		{`--- comment
SELECT 1
`, true},
		{"/* comment */ SELECT 1", true},
	}

	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			t.Parallel()
			got := isSELECTStmt(tt.in)
			if got != tt.want {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestIsCommentOnlyStmt(t *testing.T) {
	tests := []struct {
		in   string
		want bool
	}{
		{"SELECT 1", false},
		{`--- comment
SELECT 1
`, false},
		{"/* comment */ SELECT 1", false},
		{`--- comment
`, true},
		{"/* comment */ ", true},
	}

	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			t.Parallel()
			got := isCommentOnlyStmt(tt.in)
			if got != tt.want {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestHasReturningClause(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		stmt string
		want bool
	}{
		{
			name: "insert returning",
			stmt: "INSERT INTO users (name) VALUES ('alice') RETURNING id;",
			want: true,
		},
		{
			name: "lowercase returning",
			stmt: "update users set name = 'bob' returning id;",
			want: true,
		},
		{
			name: "delete returning with newline and comment",
			stmt: "DELETE FROM users -- comment\nRETURNING id;",
			want: true,
		},
		{
			name: "no returning",
			stmt: "INSERT INTO users (name) VALUES ('alice');",
			want: false,
		},
		{
			name: "returning in string literal",
			stmt: "UPDATE users SET note = 'RETURNING value';",
			want: false,
		},
		{
			name: "returning in double quoted identifier",
			stmt: `UPDATE "RETURNING" SET note = 'value';`,
			want: false,
		},
		{
			name: "returning in line comment",
			stmt: "-- RETURNING should be ignored\nSELECT 1;",
			want: false,
		},
		{
			name: "returning in block comment",
			stmt: "/* RETURNING */ SELECT 1;",
			want: false,
		},
		{
			name: "returning as part of identifier",
			stmt: "SELECT returning_value FROM users;",
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := hasReturningClause(tt.stmt); got != tt.want {
				t.Fatalf("hasReturningClause(%q) = %v, want %v", tt.stmt, got, tt.want)
			}
		})
	}
}

func TestNormalizeDSNForInMemory(t *testing.T) {
	tests := []string{
		"sqlite3://:memory:",
		"sqlite://:memory:",
		"sq://:memory:",
		"sqlite3://:memory:?_pragma=foreign_keys(1)",
	}

	for _, in := range tests {
		t.Run(in, func(t *testing.T) {
			t.Parallel()
			u, err := dburl.Parse(normalizeDSN(in))
			if err != nil {
				t.Fatal(err)
			}
			if !strings.HasPrefix(u.DSN, ":memory:") {
				t.Errorf("got %v, want DSN for in-memory database", u.DSN)
			}
		})
	}
}

func TestNormalizeDSNKeepsOtherDSN(t *testing.T) {
	tests := []string{
		"mysql://root:mypass@localhost:3306/testdb",
		// `://:memory:` past the leading scheme belongs to the driver, not to runn
		"mysql://root:mypass@localhost:3306/testdb?fallback=duckdb://:memory:",
	}

	for _, in := range tests {
		t.Run(in, func(t *testing.T) {
			t.Parallel()
			got := normalizeDSN(in)
			if got != in {
				t.Errorf("got %v, want %v", got, in)
			}
		})
	}
}

func TestNewDBRunnerAcceptsInMemoryDSN(t *testing.T) {
	tests := []string{
		"sqlite3://:memory:",
		"sqlite://:memory:",
		"sq://:memory:",
	}

	for _, dsn := range tests {
		t.Run(dsn, func(t *testing.T) {
			t.Parallel()
			if _, err := newDBRunner("db", dsn); err != nil {
				t.Error(err)
			}
		})
	}
}

func TestResolveDSNResolvesRegisteredDriver(t *testing.T) {
	sockDir := t.TempDir()
	tests := []string{
		"postgres://dbuser:dbpass@hostname:5432/dbname",
		"postgres://dbuser:dbpass@hostname:5432/dbname?sslmode=disable",
		"postgres+unix:/var/run/postgresql/dbname",
		"POSTGRES://dbuser:dbpass@hostname:5432/dbname",
		"pg://dbuser:dbpass@hostname:5432/dbname",
		"pgsql://dbuser:dbpass@hostname:5432/dbname",
		"postgresql://dbuser:dbpass@hostname:5432/dbname",
		sockDir,
		sockDir + "/dbname",
		"file:" + sockDir + "/dbname",
		"cockroachdb://dbuser@hostname/dbname",
		"cockroachdb:dbuser@hostname/dbname",
		"cockroach://dbuser@hostname:26257/dbname",
		"cr://dbuser@hostname/dbname",
		"crdb://dbuser@hostname/dbname",
		"cdb://dbuser@hostname/dbname",
		"redshift://dbuser:dbpass@hostname/dbname",
		"rs://dbuser:dbpass@hostname:5439/dbname",
		"mysql://dbuser:dbpass@hostname:3306/dbname",
		"my://dbuser:dbpass@hostname:3306/dbname",
		"sqlite:///path/to/dbname.db",
		"sqlite3:///path/to/dbname.db",
		"sq://dbname.db",
		"sqlite://:memory:",
		"spanner://test-project/test-instance/test-database",
		"sp://test-project/test-instance/test-database",
	}

	drivers := sql.Drivers()
	for _, dsn := range tests {
		t.Run(dsn, func(t *testing.T) {
			t.Parallel()
			driver, _, err := resolveDSN(dsn)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Contains(drivers, driver) {
				t.Errorf("driver %q resolved from %q is not registered: %v", driver, dsn, drivers)
			}
		})
	}
}

func TestResolveDSNOpensPostgresFamilyWithPq(t *testing.T) {
	sockDir := t.TempDir()
	tests := []struct {
		dsn  string
		want string
	}{
		{
			"postgres://dbuser:dbpass@hostname:5432/dbname?sslmode=disable",
			"dbname=dbname host=hostname password=dbpass port=5432 sslmode=disable user=dbuser",
		},
		{sockDir, "host=" + sockDir},
		{sockDir + "/dbname", "dbname=dbname host=" + sockDir},
		{"file:" + sockDir + "/dbname", "dbname=dbname host=" + sockDir},
		// values are written as is so that lib/pq reads quotes, backslashes and trailing spaces as it did in v1.11.1
		{"postgres://u:p@h/d?sslmode=disable ", "dbname=d host=h password=p sslmode=disable  user=u"},
		{"postgres://u:p@h/d ", "dbname=d  host=h password=p user=u"},
		{
			"postgres://u:p@h/d?options=%27-c%20search_path%3Dfoo%27",
			"dbname=d host=h options='-c search_path=foo' password=p user=u",
		},
		{"postgres://u:p%5C%5Cq@h/d", `dbname=d host=h password=p\\q user=u`},
		{"postgres://u:%27p%20q%27@h/d", "dbname=d host=h password='p q' user=u"},
		{
			"postgres://u:p@h/d?application_name=%27my%20app%27",
			"application_name='my app' dbname=d host=h password=p user=u",
		},
		{
			"cockroachdb://dbuser@hostname/dbname",
			"postgres://dbuser@hostname:26257/dbname?sslmode=disable",
		},
		{
			"cockroachdb://dbuser@hostname:26000/dbname?sslmode=require",
			"postgres://dbuser@hostname:26000/dbname?sslmode=require",
		},
		{
			"cockroachdb:dbuser@hostname/dbname",
			"postgres://dbuser@hostname:26257/dbname?sslmode=disable",
		},
		{
			"crdb:dbuser@hostname/dbname",
			"postgres://dbuser@hostname:26257/dbname?sslmode=disable",
		},
		{
			"cockroachdb:hostname",
			"postgres://hostname:26257/?sslmode=disable",
		},
		{
			"cockroachdb://dbuser@hostname:26257,host2:26257/dbname",
			"postgres://dbuser@hostname:26257,host2:26257/dbname?sslmode=disable",
		},
		{
			"cockroachdb://hostname/dbname?options=-c+a%3D1&options=-c+b%3D2&user=u",
			"postgres://hostname:26257/dbname?options=-c+a%3D1+-c+b%3D2&sslmode=disable&user=u",
		},
		{
			"cockroachdb://hostname/dbname?host=otherhost&user=u",
			"postgres://hostname:26257/dbname?host=otherhost&sslmode=disable&user=u",
		},
		{
			"cockroachdb://dbuser@[::1]/dbname",
			"postgres://dbuser@[::1]:26257/dbname?sslmode=disable",
		},
		{
			"redshift://dbuser@hostname/dbname",
			"postgres://dbuser@hostname:5439/dbname",
		},
		{
			"redshift:dbuser@hostname/dbname",
			"postgres://dbuser@hostname:5439/dbname",
		},
		{
			"rs:dbuser@hostname/dbname",
			"postgres://dbuser@hostname:5439/dbname",
		},
		{
			"redshift://dbuser@hostname:5439,host2:5439/dbname",
			"postgres://dbuser@hostname:5439,host2:5439/dbname",
		},
		{
			"redshift://hostname/dbname?options=-c+a%3D1&options=-c+b%3D2&user=u",
			"postgres://hostname:5439/dbname?options=-c+a%3D1+-c+b%3D2&user=u",
		},
		{
			"redshift://dbuser@hostname/dbname?user=q",
			"postgres://dbuser@hostname:5439/dbname?user=q",
		},
	}

	for _, tt := range tests {
		t.Run(tt.dsn, func(t *testing.T) {
			t.Parallel()
			driver, src, err := resolveDSN(tt.dsn)
			if err != nil {
				t.Fatal(err)
			}
			if driver != "postgres" {
				t.Errorf("got driver %q, want %q", driver, "postgres")
			}
			if src != tt.want {
				t.Errorf("got %q, want %q", src, tt.want)
			}
		})
	}
}

func TestNewDBRunnerAcceptsSpannerDSN(t *testing.T) {
	tests := []string{
		"spanner://test-project/test-instance/test-database",
		"sp://test-project/test-instance/test-database",
		"SPANNER://test-project/test-instance/test-database",
		"Sp://test-project/test-instance/test-database",
		"spanner:test-project/test-instance/test-database",
		"sp:test-project/test-instance/test-database",
		"spanner://test-project/test-instance/test-database/",
		"spanner://test-project/test-instance/test-database/extra",
	}

	for _, dsn := range tests {
		t.Run(dsn, func(t *testing.T) {
			t.Parallel()
			if _, err := newDBRunner("db", dsn); err != nil {
				t.Fatal(err)
			}
			driver, src, err := resolveDSN(dsn)
			if err != nil {
				t.Fatal(err)
			}
			const want = "projects/test-project/instances/test-instance/databases/test-database"
			if driver != "spanner" || src != want {
				t.Errorf("got (%q, %q), want (%q, %q)", driver, src, "spanner", want)
			}
		})
	}
}

func TestNewDBRunnerRejectsInvalidSpannerDSN(t *testing.T) {
	tests := []string{
		"spanner://test-project/test-instance",
		"spanner://test-project//test-database",
		"spanner:///test-project/test-instance/test-database",
		"spanner://p%2Fi%2Fd",
		"sp://u:p%2Fq@h/d",
		"spanner://p/i%2Fd",
	}

	for _, dsn := range tests {
		t.Run(dsn, func(t *testing.T) {
			t.Parallel()
			if _, err := newDBRunner("db", dsn); err == nil {
				t.Error("want error")
			}
		})
	}
}

func TestResolveDSNWritesMySQLDSNWithoutDburlDefaults(t *testing.T) {
	tests := []struct {
		dsn  string
		want string
	}{
		{"mysql://dbuser:dbpass@hostname:3306/dbname", "dbuser:dbpass@tcp(hostname:3306)/dbname"},
		{"my://dbuser:dbpass@hostname:3306/dbname", "dbuser:dbpass@tcp(hostname:3306)/dbname"},
		{"mysql://dbuser:dbpass@hostname:3306/dbname?parseTime=true", "dbuser:dbpass@tcp(hostname:3306)/dbname?parseTime=true"},
		{"mysql+unix:/var/run/mysqld/mysqld.sock/dbname", "unix(/var/run/mysqld/mysqld.sock/dbname)/"},
	}

	for _, tt := range tests {
		t.Run(tt.dsn, func(t *testing.T) {
			t.Parallel()
			driver, src, err := resolveDSN(tt.dsn)
			if err != nil {
				t.Fatal(err)
			}
			if driver != "mysql" || src != tt.want {
				t.Errorf("got (%q, %q), want (%q, %q)", driver, src, "mysql", tt.want)
			}
		})
	}
}

func TestResolveDSNOpensSQLiteWithRunnOwnDriver(t *testing.T) {
	tests := []struct {
		dsn  string
		want string
	}{
		{"sqlite:///path/to/dbname.db", "/path/to/dbname.db"},
		{"sqlite3:///path/to/dbname.db", "/path/to/dbname.db"},
		{"sq://dbname.db", "dbname.db"},
		{"sqlite://:memory:", ":memory:"},
	}

	for _, tt := range tests {
		t.Run(tt.dsn, func(t *testing.T) {
			t.Parallel()
			driver, src, err := resolveDSN(tt.dsn)
			if err != nil {
				t.Fatal(err)
			}
			if driver != moderncSqliteDriver || src != tt.want {
				t.Errorf("got (%q, %q), want (%q, %q)", driver, src, moderncSqliteDriver, tt.want)
			}
		})
	}
}

func TestDBRunnerKeepsSQLiteUnsignedBigintSigned(t *testing.T) {
	_, dsn := testutil.SQLite(t)
	t.Setenv("TEST_DB", dsn)
	o, err := New(Book("testdata/book/sqlite_unsigned_bigint.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if err := o.Run(context.Background()); err != nil {
		t.Error(err)
	}
}
