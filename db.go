package runn

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/url"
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
	_, err := dburl.Parse(normalizeDSN(dsn))
	if err != nil {
		return nil, err
	}
	return &dbRunner{
		name: name,
		dsn:  dsn,
	}, nil
}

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
	dsn = rewritePostgresFamilyDSN(dsn)
	return spannerDSNRe.ReplaceAllString(dsn, "$1:///$2")
}

// leadingSchemeRe captures the leading scheme and its optional +transport suffix.
var leadingSchemeRe = regexp.MustCompile(`^([a-zA-Z][a-zA-Z0-9.\-]*)(\+[a-zA-Z0-9]+)?:`)

// postgresFamilyDefaults lists the schemes runn opens with lib/pq, keyed by lowercased scheme.
// A non nil value holds the defaults that dburl v0.25.3 filled in for products speaking the PostgreSQL wire protocol.
// WHY: since dburl v0.43.0 these schemes resolve to the pgx driver, which runn does not register.
// WHY not dburl.Register or dburl.Unregister. Its scheme registry is global and shared with every user of runn as a library.
var postgresFamilyDefaults = func() map[string]*url.URL {
	cockroachdb := &url.URL{Host: "localhost:26257", RawQuery: "sslmode=disable"}
	redshift := &url.URL{Host: "localhost:5439"}
	return map[string]*url.URL{
		"postgres":    nil,
		"postgresql":  nil,
		"pg":          nil,
		"pgsql":       nil,
		"cockroachdb": cockroachdb,
		"cockroach":   cockroachdb,
		"cr":          cockroachdb,
		"crdb":        cockroachdb,
		"cdb":         cockroachdb,
		"redshift":    redshift,
		"rs":          redshift,
	}
}()

// pqScheme is the dburl scheme that resolves to the lib/pq driver ("postgres").
const pqScheme = "pq"

func rewritePostgresFamilyDSN(dsn string) string {
	m := leadingSchemeRe.FindStringSubmatch(dsn)
	if len(m) == 0 {
		return dsn
	}
	defaults, ok := postgresFamilyDefaults[strings.ToLower(m[1])]
	if !ok {
		return dsn
	}
	rewritten := pqScheme + m[2] + dsn[len(m[1])+len(m[2]):]
	if defaults == nil {
		return rewritten
	}
	u, err := url.Parse(rewritten)
	if err != nil || u.Opaque != "" {
		return rewritten
	}
	host, port := u.Hostname(), u.Port()
	if host == "" {
		host = defaults.Hostname()
	}
	if port == "" {
		port = defaults.Port()
	}
	u.Host = net.JoinHostPort(host, port)
	q := u.Query()
	for k, v := range defaults.Query() {
		if !q.Has(k) {
			q[k] = v
		}
	}
	u.RawQuery = q.Encode()
	return u.String()
}

// WHY: dburl v0.43.0 reads spanner://host:port/project/instance/database, so runn's spanner://project/instance/database
// fails with "missing path". An empty authority makes dburl read every segment as the path.
var spannerDSNRe = regexp.MustCompile(`^(spanner|sp)://([^/])`)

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

func isSpannerDSN(dsn string) bool {
	return strings.HasPrefix(dsn, "sp://") || strings.HasPrefix(dsn, "spanner://")
}

func connectDB(dsn string) (TxQuerier, error) {
	var (
		db  *sql.DB
		err error
	)
	if isSpannerDSN(dsn) {
		// NOTE: go-sql-spanner trys to reuse the connection internally when the same DSN is specified.
		key := atomic.AddUint64(&spannerInvalidatonKeyCounter, 1)
		d := strings.Split(strings.Split(dsn, "://")[1], "/")
		db, err = sql.Open("spanner", fmt.Sprintf(`projects/%s/instances/%s/databases/%s;workaroundConnectionInvalidationKey=%d`, d[0], d[1], d[2], key))
	} else {
		db, err = dburl.Open(normalizeDSN(dsn))
	}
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

func init() {
	if !slices.Contains(sql.Drivers(), "moderncsqlite") {
		sql.Register("moderncsqlite", &sqlite.Driver{})
	}
}
