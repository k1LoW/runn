package runn

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/url"
	"path"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"unsafe"

	"github.com/araddon/dateparse"
	_ "github.com/go-sql-driver/mysql"
	"github.com/goccy/go-json"
	"github.com/golang-sql/sqlexp"
	"github.com/golang-sql/sqlexp/nest"
	_ "github.com/googleapis/go-sql-spanner"
	"github.com/k1LoW/donegroup"
	_ "github.com/lib/pq"
	"github.com/xo/dburl"
	"modernc.org/sqlite"
)

const (
	dbStoreLastInsertIDKey = "last_insert_id"
	dbStoreRowsAffectedKey = "rows_affected"
	dbStoreRowsKey         = "rows"
)

type Querier interface {
	sqlexp.Querier
}

type TxQuerier interface {
	nest.Querier
	BeginTx(ctx context.Context, opts *nest.TxOptions) (*nest.Tx, error)
}

type dbRunner struct {
	name      string
	dsn       string
	client    TxQuerier
	hostRules hostRules
	trace     *bool
	// operatorID - The id of the operator for which the runner is defined.
	operatorID string
}

type dbQuery struct {
	stmt  string
	trace *bool
}

type DBResponse struct {
	LastInsertID int64
	RowsAffected int64
	Columns      []string
	Rows         []map[string]any
}

func newDBRunner(name, dsn string) (*dbRunner, error) {
	if _, _, err := resolveDSN(dsn); err != nil {
		return nil, err
	}
	return &dbRunner{
		name: name,
		dsn:  dsn,
	}, nil
}

const moderncSqliteDriver = "moderncsqlite"

var dsnRep = strings.NewReplacer("sqlite://", "moderncsqlite://", "sqlite3://", "moderncsqlite://", "sq://", "moderncsqlite://")

// WHY: net/url rejects `://:memory:` because `:memory:` is not a valid port ( https://go.dev/issue/75223 ).
// Rewriting it to the opaque form keeps the authority style DSN, which runn has accepted since before, usable.
// WHY not strings.Replacer: it would rewrite the literal wherever it appears, including inside a path or a
// query value. Anchoring to the leading scheme keeps the rewrite to the authority it is meant to fix.
// The scheme is matched generically rather than enumerated because dsnRep rewrites the sqlite aliases to
// moderncsqlite first, so a fixed list would depend on the order of the two substitutions.
var memoryDSNRe = regexp.MustCompile(`^([a-zA-Z][a-zA-Z0-9+.\-]*)://:memory:`)

var spannerInvalidatonKeyCounter uint64 = 0

func normalizeDSN(dsn string) string {
	if !slices.Contains(sql.Drivers(), "sqlite3") { // sqlite3 => github.com/mattn/go-sqlite3
		dsn = dsnRep.Replace(dsn)
	}
	dsn = memoryDSNRe.ReplaceAllString(dsn, "$1::memory:")
	return rewritePostgresScheme(dsn)
}

// resolveDSN returns the driver name and the data source name that runn passes to sql.Open for dsn.
func resolveDSN(dsn string) (string, string, error) {
	if src, ok, err := resolveSpannerDSN(dsn); ok {
		return spannerDriver, src, err
	}
	u, err := dburl.Parse(normalizeDSN(dsn))
	if err != nil {
		return "", "", err
	}
	switch u.SchemeName {
	case pqScheme, "postgres":
		// The postgres scheme is reached only when dburl resolves a socket directory path or a file: DSN to it
		// internally after reading the file system, which normalizeDSN cannot see.
		src, err := genPostgresDSN(u)
		if err != nil {
			return "", "", err
		}
		return pqDriver, src, nil
	case "cockroachdb", "redshift":
		return pqDriver, genPostgresWireURL(postgresWireDefaults[u.SchemeName], &u.URL), nil
	case moderncSqliteDriver:
		// WHY: since dburl v0.61.0 the moderncsqlite scheme names the driver sqlite, the instance that
		// modernc.org/sqlite registers and shares with every package in the process. runn keeps opening its own.
		return moderncSqliteDriver, u.DSN, nil
	}
	if gen, ok := generatorsWithDefaults[u.SchemeName]; ok {
		// dburl.Parse restores u.RawQuery after it generates u.DSN, so gen reads the query as written.
		src, driver, err := gen(u)
		if err != nil {
			return "", "", err
		}
		if driver == "" {
			driver = u.SchemeName
		}
		return driver, src, nil
	}
	return u.Driver, u.DSN, nil
}

// generatorsWithDefaults maps each dburl scheme that has query defaults to its DSN generator.
// WHY: since dburl v0.61.0 dburl.Parse adds query defaults to the DSN of these schemes, such as
// parseTime=true, loc=Local and sql_mode=ansi for mysql. They change what a runbook reads and how MySQL reads
// its queries, so runn writes the DSN without them as it did in v1.11.1.
// WHY not dburl.Unregister and dburl.Register without the defaults. Its scheme registry is global and shared
// with every user of runn as a library.
var generatorsWithDefaults = func() map[string]func(*dburl.URL) (string, string, error) {
	m := map[string]func(*dburl.URL) (string, string, error){}
	for _, s := range dburl.BaseSchemes() {
		if len(s.Defaults) > 0 {
			m[s.Name] = s.Generator
		}
	}
	return m
}()

// leadingSchemeRe captures the leading scheme and its optional +transport suffix.
var leadingSchemeRe = regexp.MustCompile(`^([a-zA-Z][a-zA-Z0-9.\-]*)(\+[a-zA-Z0-9]+)?:`)

// postgresSchemes lists the schemes that runn opens with lib/pq through dburl's pq scheme.
// WHY: since dburl v0.43.0 these schemes resolve to the pgx driver, which runn does not register.
// WHY not dburl.Register or dburl.Unregister. Its scheme registry is global and shared with every user of runn as a library.
var postgresSchemes = []string{"postgres", "postgresql", "pg", "pgsql"}

const (
	pqScheme      = "pq"
	pqDriver      = "postgres"
	spannerDriver = "spanner"
)

func rewritePostgresScheme(dsn string) string {
	m := leadingSchemeRe.FindStringSubmatch(dsn)
	if len(m) == 0 || !slices.Contains(postgresSchemes, strings.ToLower(m[1])) {
		return dsn
	}
	return pqScheme + dsn[len(m[1]):]
}

// postgresWireDefaults holds the URLs that dburl v0.25.3 merged into DSNs of products speaking the PostgreSQL
// wire protocol before handing them to lib/pq, keyed by dburl scheme name.
// WHY not rewrite them to pq like postgresSchemes. dburl's pq generator writes the keyword/value form, which
// splits a multi host list at the last colon, joins repeated query values with a comma instead of a space and
// lets the URL win over a query key that names the same parameter, all unlike the URL v1.11.1 passed to lib/pq.
var postgresWireDefaults = map[string]*url.URL{
	"cockroachdb": {Scheme: "postgres", Host: "localhost:26257", Path: "/", RawQuery: "sslmode=disable"},
	"redshift":    {Scheme: "postgres", Host: "localhost:5439", Path: "/"},
}

// genPostgresWireURL merges u into the defaults z as dburl v0.25.3 GenFromURL did.
func genPostgresWireURL(z, u *url.URL) string {
	user := z.User
	if u.User != nil {
		user = u.User
	}
	host, port := z.Hostname(), z.Port()
	if h := u.Hostname(); h != "" {
		host = h
	}
	if p := u.Port(); p != "" {
		port = p
	}
	// WHY: GenFromURL dropped the brackets of an IPv6 literal, which left a URL whose port cannot be told apart.
	if ip := net.ParseIP(host); ip != nil && ip.To4() == nil {
		host = "[" + host + "]"
	}
	if port != "" {
		host += ":" + port
	}
	upath, rawPath := z.Path, z.RawPath
	if u.Path != "" {
		upath = u.Path
	}
	if u.RawPath != "" {
		rawPath = u.RawPath
	}
	q := z.Query()
	for k, v := range u.Query() {
		q.Set(k, strings.Join(v, " "))
	}
	fragment := z.Fragment
	if u.Fragment != "" {
		fragment = u.Fragment
	}
	y := &url.URL{
		Scheme:   z.Scheme,
		User:     user,
		Host:     host,
		Path:     upath,
		RawPath:  rawPath,
		RawQuery: q.Encode(),
		Fragment: fragment,
	}
	return y.String()
}

// genPostgresDSN generates the keyword/value DSN for lib/pq as dburl v0.25.3 GenPostgres did.
// WHY not dburl.GenPostgres. Since dburl v0.43.0 it quotes and escapes every value holding a space, a quote or a
// backslash, so a value quoted or escaped by hand, or one with trailing spaces that lib/pq trimmed, changes meaning.
func genPostgresDSN(u *dburl.URL) (string, error) {
	host, port, dbname := u.Hostname(), u.Port(), strings.TrimPrefix(u.Path, "/")
	if host == "." {
		return "", dburl.ErrRelativePathNotSupported
	}
	if u.Transport == "unix" {
		if host == "" {
			dbname = "/" + dbname
		}
		host, port, dbname = resolvePostgresSocketDir(path.Join(host, dbname))
	}
	q := u.Query()
	q.Set("host", host)
	q.Set("port", port)
	q.Set("dbname", dbname)
	if u.User != nil {
		q.Set("user", u.User.Username())
		pass, _ := u.User.Password()
		q.Set("password", pass)
	}
	keys := slices.Sorted(maps.Keys(q))
	opts := make([]string, 0, len(keys))
	for _, k := range keys {
		if v := strings.Join(q[k], ","); v != "" {
			opts = append(opts, k+"="+v)
		}
	}
	return strings.Join(opts, " "), nil
}

// resolvePostgresSocketDir splits s into the socket directory, the port and the database name as dburl v0.25.3 did.
func resolvePostgresSocketDir(s string) (string, string, string) {
	dir := s
	for dir != "" && dir != "/" && dir != "." {
		port := ""
		i, j := strings.LastIndex(dir, ":"), strings.LastIndex(dir, "/")
		if i != -1 && i > j {
			port, dir = dir[i+1:], dir[:i]
		}
		if fi, err := dburl.Stat(dir); err == nil && fi.IsDir() {
			dbname := strings.TrimPrefix(strings.TrimPrefix(strings.TrimPrefix(s, dir), ":"+port), "/")
			return dir, port, dbname
		}
		if j != -1 {
			dir = dir[:j]
		} else {
			dir = ""
		}
	}
	return s, "", ""
}

// resolveSpannerDSN reports whether dsn has a spanner scheme and, if so, the DSN for go-sql-spanner.
// It reads spanner://project/instance/database by splitting the raw string on slashes, as connectDB did in v1.11.1,
// so any scheme case, the opaque form and segments past the database are accepted as they were then.
// WHY not dburl. Since v0.43.0 it reads spanner://host:port/project/instance/database, and it percent decodes the
// path before counting segments, which would accept a DSN whose raw segments do not name a project, an instance and
// a database.
func resolveSpannerDSN(dsn string) (string, bool, error) {
	_, rest, ok := splitSpannerDSN(dsn)
	if !ok {
		return "", false, nil
	}
	p, _, _ := strings.Cut(rest, "?")
	d := strings.Split(p, "/")
	if len(d) < 3 || d[0] == "" || d[1] == "" || d[2] == "" {
		return "", true, fmt.Errorf("invalid spanner DSN %q: want spanner://project/instance/database", dsn)
	}
	return fmt.Sprintf("projects/%s/instances/%s/databases/%s", d[0], d[1], d[2]), true, nil
}

func (rnr *dbRunner) Run(ctx context.Context, s *step) error {
	o := s.parent
	e, err := o.expandBeforeRecord(s.dbQuery, s)
	if err != nil {
		return err
	}
	q, ok := e.(map[string]any)
	if !ok {
		return fmt.Errorf("invalid query: %v", e)
	}
	query, err := parseDBQuery(q)
	if err != nil {
		return fmt.Errorf("invalid query: %v %w", q, err)
	}
	if err := rnr.run(ctx, query, s); err != nil {
		return err
	}
	return nil
}

func (rnr *dbRunner) Close() error {
	if rnr.client == nil {
		return nil
	}
	if ndb, ok := rnr.client.(*nest.DB); ok {
		if db := ndb.DB(); db != nil {
			rnr.client = nil
			return db.Close()
		}
	}
	return nil
}

func (rnr *dbRunner) Renew() error {
	// If the DSN is in-memory, keep connection ( do not renew )
	if rnr.client != nil && rnr.dsn == "" {
		return errors.New("DB runners created with the runn.DBRunner option cannot be renewed") //nostyle:errorstrings
	}
	if err := rnr.Close(); err != nil {
		return err
	}
	return nil
}

func (rnr *dbRunner) run(ctx context.Context, q *dbQuery, s *step) error {
	o := s.parent
	if rnr.client == nil {
		if len(rnr.hostRules) > 0 {
			rnr.dsn = rnr.hostRules.replaceDSN(rnr.dsn)
		}
		nx, err := connectDB(rnr.dsn)
		if err != nil {
			return err
		}
		rnr.client = nx
		if rnr.dsn != "" {
			if err := donegroup.Cleanup(ctx, func() error {
				// In the case of Reused runners, leave the cleanup to the main cleanup
				if o.id != rnr.operatorID {
					return nil
				}
				return rnr.Renew()
			}); err != nil {
				return err
			}
		}
	}
	stmts := separateStmt(q.stmt)
	out := map[string]any{}
	tx, err := rnr.client.BeginTx(ctx, &sql.TxOptions{})
	if err != nil {
		return err
	}
	// Override trace
	switch {
	case q.trace == nil && rnr.trace == nil:
		q.trace = &o.trace
	case q.trace == nil && rnr.trace != nil:
		q.trace = rnr.trace
	}
	tc, err := q.generateTraceStmtComment(s)
	if err != nil {
		return newErrUnrecoverable(err)
	}
	for _, stmt := range stmts {
		stmt = stmt + tc // add trace comment
		o.capturers.captureDBStatement(rnr.name, stmt)
		err := func() error {
			hasReturning := hasReturningClause(stmt)
			if !isSELECTStmt(stmt) && !hasReturning {
				// exec
				r, err := tx.ExecContext(ctx, stmt)
				if err != nil {
					return err
				}
				if isCommentOnlyStmt(stmt) {
					o.capturers.captureDBResponse(rnr.name, &DBResponse{})
					return nil
				}
				id, err := r.LastInsertId()
				if err != nil {
					// Some drivers (e.g. PostgreSQL) do not support LastInsertId.
					o.Debugf("failed to get last insert id: %v\n", err)
				}
				a, err := r.RowsAffected()
				if err != nil {
					// Some drivers may not support RowsAffected.
					o.Debugf("failed to get rows affected: %v\n", err)
				}
				out = map[string]any{
					string(dbStoreLastInsertIDKey): id,
					string(dbStoreRowsAffectedKey): a,
				}

				o.capturers.captureDBResponse(rnr.name, &DBResponse{
					LastInsertID: id,
					RowsAffected: a,
				})

				return nil
			}

			// query
			var rows []map[string]any
			r, err := tx.QueryContext(ctx, stmt)
			if err != nil {
				return err
			}
			defer r.Close()

			columns, err := r.Columns()
			if err != nil {
				return err
			}
			types, err := r.ColumnTypes()
			if err != nil {
				return err
			}
			for r.Next() {
				row := map[string]any{}
				vals := make([]any, len(columns))
				valsp := make([]any, len(columns))
				for i := range columns {
					valsp[i] = &vals[i]
				}
				if err := r.Scan(valsp...); err != nil {
					return err
				}
				for i, c := range columns {
					t := strings.ToUpper(types[i].DatabaseTypeName())
					if t == "UNSIGNED BIGINT" && isUint64ScanType(types[i].ScanType()) { // MySQL
						// WHY: since go-sql-driver/mysql v1.11.0 a text query returns BIGINT UNSIGNED as int64 when it
						// fits and as decimal bytes otherwise, which the []byte case below cannot read. runn has stored
						// it as uint64, as v1.10.1 returned it.
						// WHY not the type name alone. SQLite accepts UNSIGNED BIGINT as a declared type and stores
						// signed integers in it, which must stay int.
						switch v := vals[i].(type) {
						case int64:
							vals[i] = uint64(v) //nolint:gosec // the driver returns int64 for an unsigned column only when it fits
						case []byte:
							n, err := strconv.ParseUint(string(v), 10, 64)
							if err != nil {
								return newErrUnrecoverable(fmt.Errorf("invalid column: evaluated %s, but got %s(%s): %w", c, t, v, err))
							}
							vals[i] = n
						}
					}
					switch v := vals[i].(type) {
					case []byte:
						s := string(v)
						switch {
						case strings.Contains(t, "TEXT") || strings.Contains(t, "CHAR") || t == "ENUM" || t == "TIME":
							row[c] = s
						// MySQL: NUMERIC is aliased to DECIMAL. PostgreSQL: DECIMAL is aliased to NUMERIC. ( FLOAT, DOUBLE maybe not used )
						case t == "DECIMAL" || t == "NUMERIC" || t == "FLOAT" || t == "DOUBLE":
							num, err := strconv.ParseFloat(s, 64) //nostyle:repetition
							if err != nil {
								return newErrUnrecoverable(fmt.Errorf("invalid column: evaluated %s, but got %s(%v): %w", c, t, s, err))
							}
							row[c] = num
						case t == "DATE" || t == "TIMESTAMP" || t == "DATETIME": // MySQL(SSH port fowarding)
							d, err := dateparse.ParseStrict(s)
							if err != nil {
								return newErrUnrecoverable(fmt.Errorf("invalid column: evaluated %s, but got %s(%v): %w", c, t, s, err))
							}
							row[c] = d
						case t == "JSONB": // PostgreSQL JSONB
							var jsonColumn map[string]any
							err = json.Unmarshal(v, &jsonColumn)
							if err != nil {
								return newErrUnrecoverable(fmt.Errorf("invalid column: evaluated %s, but got %s(%v): %w", c, t, s, err))
							}
							row[c] = jsonColumn
						case t == "UUID": // PostgreSQL UUID
							row[c] = s
						default: // MySQL: BOOLEAN = TINYINT
							num, err := strconv.Atoi(s) //nostyle:repetition
							if err != nil {
								return newErrUnrecoverable(fmt.Errorf("invalid column: evaluated %s, but got %s(%v): %w", c, t, s, err))
							}
							row[c] = num
						}
					case string:
						switch t {
						case "JSON": // Sqlite JSON
							var jsonColumn map[string]any
							err = json.Unmarshal([]byte(v), &jsonColumn)
							if err != nil {
								return newErrUnrecoverable(fmt.Errorf("invalid column: evaluated %s, but got %s(%v): %w", c, t, v, err))
							}
							row[c] = jsonColumn
						default:
							row[c] = v
						}
					case float32: // MySQL: FLOAT
						s := strconv.FormatFloat(float64(v), 'f', -1, 32)
						num, err := strconv.ParseFloat(s, 64) //nostyle:repetition
						if err != nil {
							return newErrUnrecoverable(fmt.Errorf("invalid column: evaluated %s, but got %s(%v): %w", c, t, v, err))
						}
						row[c] = num
					case float64: // MySQL: DOUBLE
						row[c] = v
					default:
						row[c] = v
					}
				}
				rows = append(rows, row)
			}
			if err := r.Err(); err != nil {
				return err
			}

			resp := &DBResponse{
				Columns: columns,
				Rows:    rows,
			}
			result := map[string]any{
				string(dbStoreRowsKey): rows,
			}

			if hasReturning {
				rowsAffected := int64(len(rows))
				resp.RowsAffected = rowsAffected
				result[string(dbStoreRowsAffectedKey)] = rowsAffected
			}

			o.capturers.captureDBResponse(rnr.name, resp)
			out = result

			return nil
		}()
		if err != nil {
			if err := tx.Rollback(); err != nil {
				return err
			}
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	o.record(s.idx, out)
	return nil
}

func (q *dbQuery) generateTraceStmtComment(s *step) (string, error) {
	if q.trace == nil || !*q.trace {
		return "", nil
	}
	// Generate trace
	t := newTrace(s)
	// Trace structure to json
	tj, err := json.Marshal(t)
	if err != nil {
		return "", err
	}
	// Generate trace comment
	return fmt.Sprintf(" /* %s */", string(tj)), nil
}

// splitSpannerDSN reports whether dsn has a spanner or sp scheme in any case, and returns the scheme as written and
// the rest after "scheme:" without a leading "//", so the authority form and the opaque form read the same.
func splitSpannerDSN(dsn string) (string, string, bool) {
	m := leadingSchemeRe.FindStringSubmatch(dsn)
	if len(m) == 0 || m[2] != "" {
		return "", "", false
	}
	if s := strings.ToLower(m[1]); s != "spanner" && s != "sp" {
		return "", "", false
	}
	return m[1], strings.TrimPrefix(dsn[len(m[0]):], "//"), true
}

func connectDB(dsn string) (TxQuerier, error) {
	driver, src, err := resolveDSN(dsn)
	if err != nil {
		return nil, err
	}
	if driver == spannerDriver {
		// NOTE: go-sql-spanner trys to reuse the connection internally when the same DSN is specified.
		key := atomic.AddUint64(&spannerInvalidatonKeyCounter, 1)
		src = fmt.Sprintf("%s;workaroundConnectionInvalidationKey=%d", src, key)
	}
	db, err := sql.Open(driver, src)
	if err != nil {
		return nil, err
	}
	nx, err := nestTx(db)
	if err != nil {
		return nil, err
	}
	return nx, nil
}

func nestTx(client Querier) (TxQuerier, error) {
	switch c := client.(type) {
	case *sql.DB:
		return nest.Wrap(c), nil
	case *sql.Tx:
		if c == nil {
			return nil, fmt.Errorf("invalid db client: %v", c)
		}
		v := reflect.ValueOf(c).Elem()
		psv := v.FieldByName("db").Elem()
		db := (*sql.DB)(unsafe.Pointer(psv.UnsafeAddr())) //nolint:gosec
		return nest.Wrap(db), nil
	default:
		return nil, fmt.Errorf("invalid db client: %v", c)
	}
}

// reInlineComment - regexp for inline comment.
var reInlineComment = regexp.MustCompile(`\/\*.*?\*\/`)

func isSELECTStmt(stmt string) bool {
	stmt = strings.ToUpper(stmt)
	if !strings.Contains(stmt, "SELECT") {
		return false
	}
	for line := range strings.SplitSeq(stmt, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "--") || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimSpace(reInlineComment.ReplaceAllString(line, ""))
		if strings.HasPrefix(line, "SELECT") {
			return true
		}
	}
	return false
}

func hasReturningClause(stmt string) bool {
	const keyword = "RETURNING"
	var inSingleQuote, inDoubleQuote, inLineComment, inBlockComment bool
	for i := 0; i < len(stmt); i++ {
		c := stmt[i]
		if inLineComment {
			if c == '\n' {
				inLineComment = false
			}
			continue
		}
		if inBlockComment {
			if c == '*' && i+1 < len(stmt) && stmt[i+1] == '/' {
				inBlockComment = false
				i++
			}
			continue
		}
		if inSingleQuote {
			if c == '\'' {
				if i+1 < len(stmt) && stmt[i+1] == '\'' {
					i++
				} else {
					inSingleQuote = false
				}
			}
			continue
		}
		if inDoubleQuote {
			if c == '"' {
				if i+1 < len(stmt) && stmt[i+1] == '"' {
					i++
				} else {
					inDoubleQuote = false
				}
			}
			continue
		}
		switch c {
		case '\'':
			inSingleQuote = true
			continue
		case '"':
			inDoubleQuote = true
			continue
		case '-':
			if i+1 < len(stmt) && stmt[i+1] == '-' {
				inLineComment = true
				i++
				continue
			}
		case '#':
			inLineComment = true
			continue
		case '/':
			if i+1 < len(stmt) && stmt[i+1] == '*' {
				inBlockComment = true
				i++
				continue
			}
		}
		if matchesKeyword(stmt, i, keyword) && atTokenBoundary(stmt, i, len(keyword)) {
			return true
		}
	}
	return false
}

func matchesKeyword(s string, start int, keyword string) bool {
	end := start + len(keyword)
	return end <= len(s) && strings.EqualFold(s[start:end], keyword)
}

func atTokenBoundary(s string, start, keyLen int) bool {
	var before, after byte
	if start > 0 {
		before = s[start-1]
	}
	if start+keyLen < len(s) {
		after = s[start+keyLen]
	}
	return !isIdentChar(before) && !isIdentChar(after)
}

func isIdentChar(b byte) bool {
	if b == '_' {
		return true
	}
	if b >= '0' && b <= '9' {
		return true
	}
	if b >= 'A' && b <= 'Z' {
		return true
	}
	if b >= 'a' && b <= 'z' {
		return true
	}
	return false
}

func isCommentOnlyStmt(stmt string) bool {
	stmt = strings.ToUpper(stmt)
	for line := range strings.SplitSeq(stmt, "\n") {
		line = strings.TrimSpace(reInlineComment.ReplaceAllString(line, ""))
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "--") || strings.HasPrefix(line, "#") {
			continue
		}
		return false
	}
	return true
}

func separateStmt(stmt string) []string {
	stmt = strings.Trim(stmt, " \n\r")
	if !strings.Contains(stmt, ";") {
		return []string{stmt}
	}
	var (
		stmts []string
		s     []rune
	)
	ins := false
	ind := false
	for _, c := range stmt {
		s = append(s, c)
		switch c {
		case '\'':
			ins = !ins
		case '"':
			ind = !ind
		case ';':
			if !ins && !ind {
				stmts = append(stmts, strings.Trim(string(s), " \n\r"))
				s = []rune{}
			}
		}
	}
	if len(s) > 0 {
		cutset := " \n\\n\"" // When I receive a multi-line query with `key: |`, I get an unexplained string at the end. Therefore, remove it as a workaround.
		l := strings.TrimRight(string(s), cutset)
		if len(l) > 0 {
			stmts = append(stmts, l)
		}
	}
	return stmts
}

func isUint64ScanType(t reflect.Type) bool {
	return t == reflect.TypeFor[uint64]() || t == reflect.TypeFor[sql.Null[uint64]]()
}

func init() {
	if !slices.Contains(sql.Drivers(), moderncSqliteDriver) {
		sql.Register(moderncSqliteDriver, &sqlite.Driver{})
	}
}
