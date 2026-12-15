package runn

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Songmu/prompter"
	"github.com/elk-language/go-prompt"
	pstrings "github.com/elk-language/go-prompt/strings"
	"github.com/goccy/go-json"
	"github.com/goccy/go-yaml"
	"github.com/k1LoW/duration"
	"github.com/k1LoW/runn/internal/builtin"
	"github.com/k1LoW/runn/internal/expr"
	"github.com/k1LoW/runn/internal/fs"
	"github.com/k1LoW/sshc/v4"
	"github.com/samber/lo"
	"github.com/spf13/cast"
)

const noDesc = "[No Description]"

// book - Aggregated settings. runbook settings and run settings are aggregated.
type book struct {
	desc                 string
	labels               []string
	needs                map[string]string
	runners              map[string]any
	vars                 map[string]any
	secrets              []string
	rawSteps             []map[string]any
	hostRules            hostRules
	hostRulesFromOpts    hostRules
	debug                bool
	debugOnFailure       *failureDebugCoordinator
	ifCond               string
	skipTest             bool
	funcs                map[string]any
	stepKeys             []string
	path                 string // runbook file path
	httpRunners          map[string]*httpRunner
	dbRunners            map[string]*dbRunner
	grpcRunners          map[string]*grpcRunner
	cdpRunners           map[string]*cdpRunner
	sshRunners           map[string]*sshRunner
	includeRunners       map[string]*includeRunner
	agentRunners         map[string]*agentRunner
	profile              bool
	intervalStr          string
	interval             time.Duration
	loop                 *Loop
	concurrency          []string
	useMap               bool
	t                    *testing.T
	included             bool
	force                bool
	trace                bool
	attach               bool
	waitTimeout          time.Duration // waitTimout is the time to wait for sub-processes to complete after the Run or RunN context is canceled
	failFast             bool
	skipIncluded         bool
	openAPI3DocLocations []string
	grpcNoTLS            bool
	grpcProtos           []string
	grpcImportPaths      []string
	grpcBufDirs          []string
	grpcBufLocks         []string
	grpcBufConfigs       []string
	grpcBufModules       []string
	runIDs               []string
	runMatch             *regexp.Regexp
	runLabels            []string
	runSample            int
	runShardIndex        int
	runShardN            int
	runShuffle           bool
	runShuffleSeed       int64
	runConcurrent        bool
	runConcurrentMax     int
	runRandom            int
	runnerErrs           map[string]error
	beforeFuncs          []func(*RunResult) error
	afterFuncs           []func(*RunResult) error
	capturers            capturers
	stdout               io.Writer
	stderr               io.Writer
	// Skip some errors for `runn list`
	loadOnly bool
}

// LoadBook loads a runbook from the specified file path.
// It parses the YAML file and returns a book structure containing the runbook configuration.
func LoadBook(path string) (*book, error) {
	return loadBook(path, nil)
}

func loadBook(path string, store map[string]any) (_ *book, err error) {
	fp, err := fs.FetchPath(path)
	if err != nil {
		return nil, fmt.Errorf("failed to load runbook %s: %w", path, err)
	}
	f, err := os.Open(fp)
	if err != nil {
		return nil, fmt.Errorf("failed to load runbook %s: %w", path, err)
	}
	defer func() {
		if errr := f.Close(); errr != nil {
			err = errors.Join(err, fmt.Errorf("failed to load runbook %s: %w", path, errr))
		}
	}()
	bk, err := parseBook(f)
	if err != nil {
		return nil, fmt.Errorf("failed to load runbook %s: %w", path, err)
	}
	bk.path = fp
	if err := bk.parseRunners(store); err != nil {
		return nil, err
	}
	if err := bk.parseVars(store); err != nil {
		return nil, err
	}

	return bk, nil
}

// Desc returns the description of the runbook.
func (bk *book) Desc() string {
	return bk.desc
}

// If returns the condition string that determines whether the runbook should be executed.
func (bk *book) If() string {
	return bk.ifCond
}

func (bk *book) parseRunners(store map[string]any) error {
	// parse SSH Runners first for port forwarding
	var notSSHRunners []string
	if store != nil {
		r, err := expr.EvalExpand(bk.runners, store)
		if err != nil {
			return err
		}
		var ok bool
		bk.runners, ok = r.(map[string]any)
		if !ok {
			return fmt.Errorf("failed to cast: %v", r)
		}
	}
	for k, v := range bk.runners {
		if detectSSHRunner(v) {
			if err := bk.parseRunner(k, v); err != nil {
				bk.runnerErrs[k] = err
			}
			continue
		}
		notSSHRunners = append(notSSHRunners, k)
	}
	for _, k := range notSSHRunners {
		v := bk.runners[k]
		if err := bk.parseRunner(k, v); err != nil {
			bk.runnerErrs[k] = err
		}
	}
	return nil
}

func (bk *book) parseVars(store map[string]any) error {
	if store != nil {
		v, err := expr.EvalExpand(bk.vars, store)
		if err != nil {
			return err
		}
		var ok bool
		bk.vars, ok = v.(map[string]any)
		if !ok {
			return fmt.Errorf("failed to cast: %v", v)
		}
	}
	for k, v := range bk.vars {
		root, err := bk.generateOperatorRoot()
		if err != nil {
			return err
		}
		ev, err := evaluateSchema(v, root, store)
		if err != nil {
			return err
		}
		bk.vars[k] = ev
	}
	return nil
}

func isCDPAddr(addr string) bool {
	return strings.HasPrefix(addr, "cdp://") || strings.HasPrefix(addr, "chrome://")
}

func (bk *book) parseRunner(k string, v any) error {
	delete(bk.runnerErrs, k)

	switch vv := v.(type) {
	case string:
		switch {
		case strings.HasPrefix(vv, "https://") || strings.HasPrefix(vv, "http://"):
			hc, err := newHTTPRunner(k, vv)
			if err != nil {
				return err
			}
			bk.httpRunners[k] = hc
		case strings.HasPrefix(vv, "grpc://"):
			addr := strings.TrimPrefix(vv, "grpc://")
			gc, err := newGrpcRunner(k, addr)
			if err != nil {
				return err
			}
			bk.grpcRunners[k] = gc
		case isCDPAddr(vv):
			remote := strings.TrimPrefix(strings.TrimPrefix(vv, "cdp://"), "chrome://")
			cc, err := newCDPRunner(k, remote)
			if err != nil {
				return err
			}
			bk.cdpRunners[k] = cc
		case strings.HasPrefix(vv, "ssh://"):
			addr := strings.TrimPrefix(vv, "ssh://")
			sc, err := newSSHRunner(k, addr)
			if err != nil {
				return err
			}
			bk.sshRunners[k] = sc
		default:
			dc, err := newDBRunner(k, vv)
			if err != nil {
				return err
			}
			bk.dbRunners[k] = dc
		}
	case map[string]any:
		tmp, err := yaml.Marshal(vv)
		if err != nil {
			return err
		}
		detect := false

		// HTTP Runner
		detect, err = bk.parseHTTPRunnerWithDetailed(k, tmp)
		if err != nil {
			return err
		}

		// gRPC Runner
		if !detect {
			detect, err = bk.parseGRPCRunnerWithDetailed(k, tmp)
			if err != nil {
				return err
			}
		}

		// DB Runner
		if !detect {
			detect, err = bk.parseDBRunnerWithDetailed(k, tmp)
			if err != nil {
				return err
			}
		}

		// SSH Runner
		if !detect {
			detect, err = bk.parseSSHRunnerWithDetailed(k, tmp)
			if err != nil {
				return err
			}
		}

		// CDP Runner
		if !detect {
			detect, err = bk.parseCDPRunnerWithDetailed(k, tmp)
			if err != nil {
				return err
			}
		}

		// Include Runner
		if !detect {
			detect, err = bk.parseIncludeRunnerWithDetailed(k, tmp)
			if err != nil {
				return err
			}
		}

		// Agent Runner
		if !detect {
			detect, err = bk.parseAgentRunnerWithDetailed(k, tmp)
			if err != nil {
				return err
			}
		}

		if !detect {
			return fmt.Errorf("cannot detect runner: %s", string(tmp))
		}
	}

	return nil
}

func (bk *book) parseHTTPRunnerWithDetailed(name string, b []byte) (bool, error) {
	c := &httpRunnerConfig{}
	if err := yaml.Unmarshal(b, c); err != nil {
		return false, nil
	}
	if c.Endpoint == "" {
		return false, nil
	}
	root, err := bk.generateOperatorRoot()
	if err != nil {
		return false, err
	}
	r, err := newHTTPRunner(name, c.Endpoint)
	if err != nil {
		return false, err
	}
	bk.httpRunners[name] = r

	if c.NotFollowRedirect {
		r.client.CheckRedirect = notFollowRedirectFn
	}
	r.multipartBoundary = c.MultipartBoundary
	if c.OpenAPI3DocLocation != "" && !strings.HasPrefix(c.OpenAPI3DocLocation, "https://") && !strings.HasPrefix(c.OpenAPI3DocLocation, "http://") && !strings.HasPrefix(c.OpenAPI3DocLocation, "/") {
		c.OpenAPI3DocLocation, err = fs.Path(c.OpenAPI3DocLocation, root)
		if err != nil {
			return false, err
		}
	}
	if c.CACert != "" {
		p, err := fs.Path(c.CACert, root)
		if err != nil {
			return false, err
		}
		b, err := fs.ReadFile(p)
		if err != nil {
			return false, err
		}
		r.cacert = b
	}
	if c.Cert != "" {
		p, err := fs.Path(c.Cert, root)
		if err != nil {
			return false, err
		}
		b, err := fs.ReadFile(p)
		if err != nil {
			return false, err
		}
		r.cert = b
	}
	if c.Key != "" {
		p, err := fs.Path(c.Key, root)
		if err != nil {
			return false, err
		}
		b, err := fs.ReadFile(p)
		if err != nil {
			return false, err
		}
		r.key = b
	}
	r.skipVerify = c.SkipVerify
	if c.Timeout != "" {
		r.client.Timeout, err = duration.Parse(c.Timeout)
		if err != nil {
			return false, fmt.Errorf("timeout in HttpRunnerConfig is invalid: %w", err)
		}
	}
	r.useCookie = c.UseCookie
	r.trace = c.Trace.Enable
	r.traceHeaderName = c.Trace.HeaderName
	hv, err := newHttpValidator(c)
	if err != nil {
		return false, err
	}
	r.validator = hv
	return true, nil
}

func (bk *book) parseGRPCRunnerWithDetailed(name string, b []byte) (bool, error) {
	c := &grpcRunnerConfig{}
	if err := yaml.Unmarshal(b, c); err != nil {
		return false, nil
	}
	if c.Addr == "" || isCDPAddr(c.Addr) {
		return false, nil
	}
	root, err := bk.generateOperatorRoot()
	if err != nil {
		return false, err
	}
	r, err := newGrpcRunner(name, c.Addr)
	if err != nil {
		return false, err
	}
	r.tls = c.TLS
	if len(c.cacert) != 0 {
		r.cacert = c.cacert
	} else if c.CACert != "" {
		p, err := fs.Path(c.CACert, root)
		if err != nil {
			return false, err
		}
		b, err := fs.ReadFile(p)
		if err != nil {
			return false, err
		}
		r.cacert = b
	}
	if len(c.cert) != 0 {
		r.cert = c.cert
	} else if c.Cert != "" {
		p, err := fs.Path(c.Cert, root)
		if err != nil {
			return false, err
		}
		b, err := fs.ReadFile(p)
		if err != nil {
			return false, err
		}
		r.cert = b
	}
	if len(c.key) != 0 {
		r.key = c.key
	} else if c.Key != "" {
		p, err := fs.Path(c.Key, root)
		if err != nil {
			return false, err
		}
		b, err := fs.ReadFile(p)
		if err != nil {
			return false, err
		}
		r.key = b
	}
	r.skipVerify = c.SkipVerify
	for _, p := range c.ImportPaths {
		pp, err := fs.Path(p, root)
		if err != nil {
			return false, err
		}
		r.importPaths = append(r.importPaths, pp)
	}
	for _, p := range c.Protos {
		pp, err := fs.Path(p, root)
		if err != nil {
			return false, err
		}
		r.protos = append(r.protos, pp)
	}
	for _, p := range c.BufDirs {
		pp, err := fs.Path(p, root)
		if err != nil {
			return false, err
		}
		r.bufDirs = append(r.bufDirs, pp)
	}
	for _, p := range c.BufLocks {
		pp, err := fs.Path(p, root)
		if err != nil {
			return false, err
		}
		r.bufLocks = append(r.bufLocks, pp)
	}
	for _, p := range c.BufConfigs {
		pp, err := fs.Path(p, root)
		if err != nil {
			return false, err
		}
		r.bufConfigs = append(r.bufConfigs, pp)
	}
	r.bufModules = c.BufModules
	r.trace = c.Trace.Enable
	r.traceHeaderName = c.Trace.HeaderName

	bk.grpcRunners[name] = r
	return true, nil
}

func (bk *book) parseDBRunnerWithDetailed(name string, b []byte) (bool, error) {
	c := &dbRunnerConfig{}
	if err := yaml.Unmarshal(b, c); err != nil {
		return false, nil
	}
	if c.DSN == "" {
		return false, nil
	}
	r, err := newDBRunner(name, c.DSN)
	if err != nil {
		return false, err
	}
	r.trace = c.Trace
	bk.dbRunners[name] = r
	return true, nil
}

func (bk *book) parseSSHRunnerWithDetailed(name string, b []byte) (bool, error) {
	c := &sshRunnerConfig{}
	if err := yaml.Unmarshal(b, c); err != nil {
		return false, nil
	}
	if c.Host == "" && c.Hostname == "" {
		return false, nil
	}
	if err := c.validate(); err != nil {
		return false, err
	}
	host := c.Host
	if host == "" {
		host = c.Hostname
	}
	root, err := bk.generateOperatorRoot()
	if err != nil {
		return false, err
	}
	var opts []sshc.Option
	if c.SSHConfig != "" {
		p, err := fs.Path(c.SSHConfig, root)
		if err != nil {
			return false, err
		}
		if _, err := os.Stat(p); err != nil {
			return false, err
		}
		opts = append(opts, sshc.ClearConfig(), sshc.ConfigPath(p))
	}
	if c.Hostname != "" {
		opts = append(opts, sshc.Hostname(c.Hostname))
	}
	if c.User != "" {
		opts = append(opts, sshc.User(c.User))
	}
	if c.Port != 0 {
		opts = append(opts, sshc.Port(c.Port))
	}
	if c.IdentityFile != "" {
		p, err := fs.Path(c.IdentityFile, root)
		if err != nil {
			return false, err
		}
		b, err := fs.ReadFile(p)
		if err != nil {
			return false, err
		}
		opts = append(opts, sshc.IdentityKey(b))
	} else if c.IdentityKey != "" {
		opts = append(opts, sshc.IdentityKey([]byte(repairKey(c.IdentityKey))))
	}
	var lf *sshLocalForward
	if c.LocalForward != "" {
		c.KeepSession = true
		if strings.Count(c.LocalForward, ":") != 2 {
			return false, fmt.Errorf("invalid SSH runner: %q: invalid localForward option: %s", name, c.LocalForward)
		}
		splitted := strings.SplitN(c.LocalForward, ":", 2)
		lf = &sshLocalForward{
			local:  fmt.Sprintf("127.0.0.1:%s", splitted[0]),
			remote: splitted[1],
		}
	}
	opts = append(opts, sshc.AuthMethod(sshKeyboardInteractive(c.KeyboardInteractive)))

	r := &sshRunner{
		name:         name,
		addr:         host,
		keepSession:  c.KeepSession,
		localForward: lf,
		opts:         opts,
	}

	if r.keepSession {
		client, err := sshc.NewClient(host, opts...)
		if err != nil {
			return false, err
		}
		r.client = client
		if err := r.startSession(); err != nil {
			return false, err
		}
	}

	bk.sshRunners[name] = r
	return true, nil
}

func (bk *book) parseIncludeRunnerWithDetailed(name string, b []byte) (bool, error) {
	c := &includeRunnerConfig{}
	if err := yaml.Unmarshal(b, c); err != nil {
		return false, nil
	}
	if c.Path == "" {
		return false, nil
	}
	r := &includeRunner{
		name:   name,
		path:   c.Path,
		params: c.Params,
	}

	bk.includeRunners[name] = r
	return true, nil
}

func (bk *book) parseCDPRunnerWithDetailed(name string, b []byte) (bool, error) {
	c := &cdpRunnerConfig{}
	if err := yaml.Unmarshal(b, c); err != nil {
		return false, nil
	}
	// Check if either Addr, Flags, or Timeout is set
	if c.Addr == "" && len(c.Flags) == 0 && c.Timeout == "" {
		return false, nil
	}
	// Default to "new" if no addr specified
	remote := "new"
	if c.Addr != "" {
		remote = strings.TrimPrefix(strings.TrimPrefix(c.Addr, "cdp://"), "chrome://")
	}
	cc, err := newCDPRunnerWithOptions(name, remote, c.Flags)
	if err != nil {
		return false, err
	}
	// Apply timeout if specified
	if c.Timeout != "" {
		if err := applyCDPTimeout(cc, c.Timeout); err != nil {
			return false, err
		}
	}
	bk.cdpRunners[name] = cc
	return true, nil
}

func (bk *book) parseAgentRunnerWithDetailed(name string, b []byte) (bool, error) {
	c := &AgentRunnerConfig{}
	if err := yaml.Unmarshal(b, c); err != nil {
		return false, nil
	}
	if c.Agent == "" {
		return false, nil
	}
	r, err := newAgentRunner(name, c)
	if err != nil {
		return false, err
	}
	bk.agentRunners[name] = r
	return true, nil
}

func (bk *book) applyOptions(opts ...Option) error {
	// First, execute Scopes()
	for _, opt := range opts {
		_ = opt(nil)
	}
	if err := bk.applyBuiltinFunctions(); err != nil {
		return err
	}
	for _, opt := range opts {
		if err := opt(bk); err != nil {
			return err
		}
	}
	// bk.path is required for builtin.File.
	if _, ok := bk.funcs["file"]; !ok {
		root, err := bk.generateOperatorRoot()
		if err != nil {
			return err
		}
		if err := Func("file", builtin.File(root))(bk); err != nil {
			return err
		}
	}
	return nil
}

// generateOperatorRoot generates the root path of the operator.
func (bk *book) generateOperatorRoot() (string, error) {
	if bk.path != "" {
		return filepath.Dir(bk.path), nil
	} else {
		wd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		return wd, nil
	}
}

// normalizeVarsJSON normalizes vars via JSON round-trip to match json.Marshal behavior.
func (bk *book) normalizeVarsJSON() error {
	if len(bk.vars) == 0 {
		return nil
	}
	b, err := json.Marshal(bk.vars)
	if err != nil {
		return fmt.Errorf("invalid vars: %w", err)
	}
	if err := json.Unmarshal(b, &bk.vars); err != nil {
		return fmt.Errorf("invalid vars: %w", err)
	}
	return nil
}

func (bk *book) merge(loaded *book) error {
	bk.path = loaded.path
	bk.desc = loaded.desc
	bk.labels = loaded.labels
	bk.needs = loaded.needs
	bk.ifCond = loaded.ifCond
	bk.useMap = loaded.useMap
	maps.Copy(bk.runners, loaded.runners)
	maps.Copy(bk.httpRunners, loaded.httpRunners)
	maps.Copy(bk.dbRunners, loaded.dbRunners)
	maps.Copy(bk.grpcRunners, loaded.grpcRunners)
	maps.Copy(bk.cdpRunners, loaded.cdpRunners)
	maps.Copy(bk.sshRunners, loaded.sshRunners)
	maps.Copy(bk.includeRunners, loaded.includeRunners)
	maps.Copy(bk.agentRunners, loaded.agentRunners)
	maps.Copy(bk.vars, loaded.vars)
	bk.secrets = append(bk.secrets, loaded.secrets...)
	bk.runnerErrs = loaded.runnerErrs
	bk.rawSteps = loaded.rawSteps
	bk.hostRules = loaded.hostRules
	bk.hostRulesFromOpts = loaded.hostRulesFromOpts
	bk.stepKeys = loaded.stepKeys
	if !bk.debug {
		bk.debug = loaded.debug
	}
	if !bk.skipTest {
		bk.skipTest = loaded.skipTest
	}
	if !bk.force {
		bk.force = loaded.force
	}
	if !bk.trace {
		bk.trace = loaded.trace
	}
	bk.loop = loaded.loop
	bk.concurrency = loaded.concurrency
	bk.openAPI3DocLocations = loaded.openAPI3DocLocations
	bk.grpcNoTLS = loaded.grpcNoTLS
	bk.grpcProtos = loaded.grpcProtos
	bk.grpcImportPaths = loaded.grpcImportPaths
	bk.grpcBufDirs = loaded.grpcBufDirs
	bk.grpcBufLocks = loaded.grpcBufLocks
	bk.grpcBufConfigs = loaded.grpcBufConfigs
	bk.grpcBufModules = loaded.grpcBufModules
	if loaded.intervalStr != "" {
		bk.interval = loaded.interval
	}
	return nil
}

// applyBuiltinFunctions - Set up built-in functions to runner.
func (bk *book) applyBuiltinFunctions() error {
	// Built-in functions are added at the beginning of an option and are overridden by subsequent options
	opts := []Option{
		// NOTE: Please add here the built-in functions you want to enable.
		Func("url", builtin.Url),
		Func("urlencode", url.QueryEscape),
		Func("bool", cast.ToBool),
		Func("time", builtin.Time),
		Func("compare", builtin.Compare),
		Func("diff", builtin.Diff),
		Func("intersect", builtin.Intersect),
		Func("pick", builtin.Pick),
		Func("omit", builtin.Omit),
		Func("merge", builtin.Merge),
		Func("input", func(msg, defaultMsg any) string {
			return promptOrDefault(&prompter.Prompter{Message: cast.ToString(msg), Default: cast.ToString(defaultMsg)})
		}),
		Func("secret", func(msg any) string {
			return prompter.Password(cast.ToString(msg))
		}),
		Func("select", func(msg any, list []any, defaultSelect any) string {
			choices := lo.Map(list, func(v any, _ int) string { return cast.ToString(v) })

			var completer prompt.Completer = func(d prompt.Document) ([]prompt.Suggest, pstrings.RuneNumber, pstrings.RuneNumber) {
				endIndex := d.CurrentRuneIndex()
				w := d.GetWordBeforeCursor()
				startIndex := endIndex - pstrings.RuneCount([]byte(w))
				var s []prompt.Suggest
				for _, v := range choices {
					s = append(s, prompt.Suggest{Text: v})
				}
				return prompt.FilterHasPrefix(s, w, true), startIndex, endIndex
			}
			for {
				opts := []prompt.Option{
					prompt.WithCompleter(completer),
				}
				if cast.ToString(defaultSelect) == "" {
					opts = append(opts, prompt.WithPrefix(fmt.Sprintf("%s: ", cast.ToString(msg))))
				} else {
					opts = append(opts, prompt.WithPrefix(fmt.Sprintf("%s [%s]: ", cast.ToString(msg), cast.ToString(defaultSelect))))
				}
				selected := prompt.Input(opts...)
				if selected == "" {
					return cast.ToString(defaultSelect)
				}
				if !slices.Contains(choices, selected) {
					fmt.Println("Invalid selection. Please try again.")
					continue
				}
				return selected
			}
		}),
		Func("basename", filepath.Base),
		Func("faker", builtin.NewFaker()),
		Func("jwt", builtin.NewJwt()),
		Func("hash", builtin.NewHash()),
	}
	for _, opt := range opts {
		if err := opt(bk); err != nil {
			return err
		}
	}
	return nil
}

func detectSSHRunner(v any) bool {
	switch vv := v.(type) {
	case string:
		if strings.HasPrefix(vv, "ssh://") {
			return true
		}
	case map[string]any:
		b, err := yaml.Marshal(vv)
		if err != nil {
			return false
		}
		c := &sshRunnerConfig{}
		if err := yaml.Unmarshal(b, c); err != nil {
			return false
		}
		if c.Host == "" && c.Hostname == "" {
			return false
		}
		return true
	}
	return false
}

func newBook() *book {
	return &book{
		runners:        map[string]any{},
		vars:           map[string]any{},
		rawSteps:       []map[string]any{},
		funcs:          map[string]any{},
		httpRunners:    map[string]*httpRunner{},
		dbRunners:      map[string]*dbRunner{},
		grpcRunners:    map[string]*grpcRunner{},
		cdpRunners:     map[string]*cdpRunner{},
		sshRunners:     map[string]*sshRunner{},
		includeRunners: map[string]*includeRunner{},
		agentRunners:   map[string]*agentRunner{},
		interval:       0 * time.Second,
		runnerErrs:     map[string]error{},
		stdout:         os.Stdout,
		stderr:         os.Stderr,
	}
}

func loadBookFromInline(c *includeConfig, parentPath string, store map[string]any) (*book, error) {
	bk := newBook()
	// Deep copy rawSteps to avoid destructive modification by appendStep/pop
	bk.rawSteps = make([]map[string]any, len(c.rawSteps))
	for i, s := range c.rawSteps {
		bk.rawSteps[i] = maps.Clone(s)
	}
	bk.stepKeys = c.stepKeys
	bk.useMap = c.useMap
	// Use a synthetic path to avoid bookPath collision with the parent,
	// while keeping the same directory for root resolution.
	bk.path = filepath.Join(filepath.Dir(parentPath), fmt.Sprintf("%s.inline-%p", filepath.Base(parentPath), c))

	if c.desc != "" {
		bk.desc = c.desc
	} else {
		bk.desc = noDesc
	}

	if c.runners != nil {
		bk.runners = maps.Clone(c.runners)
	}
	if c.inlineVars != nil {
		bk.vars = maps.Clone(c.inlineVars)
	}

	if err := bk.normalizeVarsJSON(); err != nil {
		return nil, err
	}
	if err := bk.parseRunners(store); err != nil {
		return nil, err
	}
	if err := bk.parseVars(store); err != nil {
		return nil, err
	}

	for k := range bk.runners {
		if err := validateRunnerKey(k); err != nil {
			return nil, err
		}
	}
	for i, s := range bk.rawSteps {
		if err := validateStepKeys(s); err != nil {
			return nil, fmt.Errorf("invalid inline include steps[%d]. %w: %s", i, err, s)
		}
	}

	return bk, nil
}

func parseBook(in io.Reader) (*book, error) {
	rb, err := ParseRunbook(in)
	if err != nil {
		return nil, err
	}
	bk, err := rb.toBook()
	if err != nil {
		return nil, err
	}

	if err := bk.normalizeVarsJSON(); err != nil {
		return nil, err
	}

	if bk.desc == "" {
		bk.desc = noDesc
	}

	if bk.intervalStr != "" {
		d, err := parseDuration(bk.intervalStr)
		if err != nil {
			return nil, fmt.Errorf("invalid interval: %w", err)
		}
		bk.interval = d
	}

	for k := range bk.runners {
		if err := validateRunnerKey(k); err != nil {
			return nil, err
		}
	}

	for i, s := range bk.rawSteps {
		if err := validateStepKeys(s); err != nil {
			return nil, fmt.Errorf("invalid steps[%d]. %w: %s", i, err, s)
		}
	}

	return bk, nil
}

func validateRunnerKey(k string) error {
	if k == includeRunnerKey || k == testRunnerKey || k == dumpRunnerKey || k == execRunnerKey || k == bindRunnerKey || k == runnerRunnerKey {
		return fmt.Errorf("runner name %q is reserved for built-in runner", k)
	}
	if k == ifSectionKey || k == descSectionKey || k == loopSectionKey || k == deferSectionKey || k == forceSectionKey {
		return fmt.Errorf("runner name %q is reserved for built-in section", k)
	}
	return nil
}

// applyCDPTimeout applies the timeout configuration to a CDP runner.
// Returns nil if timeout is empty string (using default).
func applyCDPTimeout(r *cdpRunner, timeout string) error {
	if timeout == "" {
		return nil
	}
	d, err := duration.Parse(timeout)
	if err != nil {
		return fmt.Errorf("timeout in CDPRunnerConfig is invalid: %w", err)
	}
	r.timeoutByStep = d
	return nil
}

func validateStepKeys(s map[string]any) error {
	if len(s) == 0 {
		return errors.New("step must specify at least one runner")
	}
	var mainRunnerKey string
	mainRunner := 0
	subRunner := 0
	for k := range s {
		if k == ifSectionKey || k == descSectionKey || k == loopSectionKey || k == deferSectionKey || k == forceSectionKey {
			continue
		}
		if k == testRunnerKey || k == dumpRunnerKey || k == bindRunnerKey {
			subRunner += 1
			continue
		}
		mainRunner += 1
		mainRunnerKey = k
	}
	if mainRunner > 1 {
		return errors.New("runners that cannot be running at the same time are specified")
	}
	if mainRunnerKey == runnerRunnerKey && subRunner > 0 {
		return errors.New("runner: runner cannot be used with other runners")
	}

	return nil
}

func repairKey(in string) string {
	repairRep := strings.NewReplacer("-----BEGIN OPENSSH PRIVATE KEY-----", "-----BEGIN_OPENSSH_PRIVATE_KEY-----", "-----END OPENSSH PRIVATE KEY-----", "-----END_OPENSSH_PRIVATE_KEY-----", " ", "\n", "-----BEGIN_OPENSSH_PRIVATE_KEY-----", "-----BEGIN OPENSSH PRIVATE KEY-----", "-----END_OPENSSH_PRIVATE_KEY-----", "-----END OPENSSH PRIVATE KEY-----")
	return repairRep.Replace(repairRep.Replace(in))
}
