package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/izzamoe/auto-deploy/internal/client"
)

// `auto-deploy ctl` (003 N, FR-051; Q8 = a subcommand of the one binary): a non-interactive CLI over
// the admin API for people and scripts. The token comes from AUTODEPLOY_TOKEN or --token-file and is
// never accepted on the command line; a deploy from CI can use the app's webhook secret instead
// (AUTODEPLOY_DEPLOY_TOKEN). Exit codes: contracts/failure-codes.md §3.

// runCtlFn is the seam for the "ctl" subcommand (tests replace it).
var runCtlFn = func(args []string) int { return runCtl(args, os.Getenv, os.Stdout, os.Stderr) }

// ctlWaitPause is the least gap between two long polls (a variable so tests are quick).
var ctlWaitPause = 500 * time.Millisecond

const (
	ctlDefaultURL      = "http://127.0.0.1:9000"
	ctlDefaultTimeout  = 300
	ctlDefaultMaxBytes = 80 * 1024 // NFR-012: the default output of logs and diagnose
	ctlMaxTimeout      = 3600
)

const ctlUsageText = `Usage: auto-deploy ctl <command> [arguments] [flags]

Commands:
  context [app]                       who you are, what you may touch, what exists
  apps                                list the apps
  deploy <app> <tag> [--wait]         queue a deploy (with AUTODEPLOY_DEPLOY_TOKEN: deploy <tag> [--wait])
  preflight <app> <tag>               check a deploy without queueing it
  job <jobId> [--wait]                status of a job
  logs <jobId> | logs --app <app>     log of a job or of the app's service
  diagnose <app> [--job <jobId>]      cause and next steps of the last failed deploy
  rollback <app> <previous|tag> --reason <text> [--wait]
  propose <action> --reason <text> [--app <app>] [--params <json> | --params-file <file>]
  proposal <proposalId>               status of a proposal
  plan | apply                        manifests (arrive in a later release)

Flags (any command): --json  --url <server>  --token-file <file>
  --wait --timeout <seconds>  (deploy, rollback, job)   --idempotency-key <key>  (deploy, rollback)
  --lines <n> --max-bytes <n>  (logs)

Environment: AUTODEPLOY_URL (default ` + ctlDefaultURL + `), AUTODEPLOY_TOKEN, AUTODEPLOY_DEPLOY_TOKEN.
The token is never taken from the command line.
Exit codes: 0 ok, 1 usage/validation, 2 auth, 3 forbidden, 4 approval required, 5 not found, 6 conflict,
7 rate limited/queue full, 8 wait timed out, 10 artifact/download, 20 health, 21 restart/unit/install,
30 rollback, 40 canceled/interrupted, 50 internal/unexpected.
`

// plainCommandName is what may be echoed back as an unknown command (never a long or odd string: it could be a secret).
var plainCommandName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,30}$`)

var idempotencyKeyPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)

var errTokenOnArgv = errors.New("tokens are not accepted on the command line (argv is visible to other users); set AUTODEPLOY_TOKEN or use --token-file")

// refuseToken makes any --token flag a usage error without echoing its value.
type refuseToken struct{ hit *bool }

func (r refuseToken) String() string   { return "" }
func (r refuseToken) Set(string) error { *r.hit = true; return errTokenOnArgv }
func (r refuseToken) IsBoolFlag() bool { return false }

type ctlRun struct {
	getenv func(string) string
	out    io.Writer
	errw   io.Writer
	ctx    context.Context
}

// cmdFlags are the flags every command accepts, plus the command's own on fs.
type cmdFlags struct {
	fs        *flag.FlagSet
	url       string
	tokenFile string
	asJSON    bool
	tokenHit  bool
}

func (r *ctlRun) flags(name string) *cmdFlags {
	cf := &cmdFlags{fs: flag.NewFlagSet("ctl "+name, flag.ContinueOnError)}
	cf.fs.SetOutput(io.Discard)
	cf.fs.Usage = func() {}
	cf.fs.StringVar(&cf.url, "url", "", "server URL")
	cf.fs.StringVar(&cf.tokenFile, "token-file", "", "file holding the token")
	cf.fs.BoolVar(&cf.asJSON, "json", false, "stable JSON output")
	cf.fs.Var(refuseToken{hit: &cf.tokenHit}, "token", "never accepted")
	return cf
}

// parse accepts flags before, between and after the positional arguments.
func (r *ctlRun) parse(cf *cmdFlags, args []string) (pos []string, ok bool) {
	for {
		if err := cf.fs.Parse(args); err != nil {
			if cf.tokenHit {
				r.fail(1, errTokenOnArgv.Error())
			} else if errors.Is(err, flag.ErrHelp) {
				fmt.Fprint(r.out, ctlUsageText)
			} else {
				r.fail(1, strings.TrimSpace(client.StripControl(err.Error())))
			}
			return nil, false
		}
		args = cf.fs.Args()
		if len(args) == 0 {
			return pos, true
		}
		pos = append(pos, args[0])
		args = args[1:]
	}
}

func (r *ctlRun) fail(code int, msg string) int {
	fmt.Fprintf(r.errw, "error: %s\n", msg)
	return code
}

// runCtl runs one `auto-deploy ctl` command and returns the process exit code.
func runCtl(args []string, getenv func(string) string, out, errw io.Writer) int {
	r := &ctlRun{getenv: getenv, out: out, errw: errw, ctx: context.Background()}
	if len(args) == 0 {
		fmt.Fprint(errw, ctlUsageText)
		return client.ExitUsage
	}
	cmd, rest := args[0], args[1:]
	if strings.HasPrefix(cmd, "-") && cmd != "-h" && cmd != "--help" {
		// Flags come after the command. Nothing of this argument is echoed: it may be a token.
		if strings.Contains(strings.ToLower(cmd), "token") {
			return r.fail(client.ExitUsage, errTokenOnArgv.Error())
		}
		return r.fail(client.ExitUsage, "give the command first: auto-deploy ctl <command> [flags] (auto-deploy ctl help)")
	}
	switch cmd {
	case "help", "-h", "--help":
		fmt.Fprint(out, ctlUsageText)
		return client.ExitOK
	case "context":
		return r.cmdContext(rest)
	case "apps":
		return r.cmdApps(rest)
	case "deploy":
		return r.cmdDeploy(rest)
	case "preflight":
		return r.cmdPreflight(rest)
	case "job":
		return r.cmdJob(rest)
	case "logs":
		return r.cmdLogs(rest)
	case "diagnose":
		return r.cmdDiagnose(rest)
	case "rollback":
		return r.cmdRollback(rest)
	case "propose":
		return r.cmdPropose(rest)
	case "proposal":
		return r.cmdProposal(rest)
	case "plan", "apply":
		return r.fail(client.ExitUsage, fmt.Sprintf("%q is not available in this release (manifests arrive in a later release)", cmd))
	}
	if plainCommandName.MatchString(cmd) {
		fmt.Fprintf(errw, "auto-deploy ctl: unknown command %q\n\n%s", cmd, ctlUsageText)
	} else {
		fmt.Fprintf(errw, "auto-deploy ctl: unknown command\n\n%s", ctlUsageText)
	}
	return client.ExitUsage
}

// ---- credentials and client ----

func (r *ctlRun) serverURL(cf *cmdFlags) string {
	if cf.url != "" {
		return cf.url
	}
	if v := strings.TrimSpace(r.getenv("AUTODEPLOY_URL")); v != "" {
		return v
	}
	return ctlDefaultURL
}

// adminClient builds the client of the admin API: the token of AUTODEPLOY_TOKEN or --token-file.
func (r *ctlRun) adminClient(cf *cmdFlags) (*client.Client, int) {
	token := strings.TrimSpace(r.getenv("AUTODEPLOY_TOKEN"))
	if cf.tokenFile != "" {
		b, err := os.ReadFile(cf.tokenFile)
		if err != nil {
			return nil, r.fail(client.ExitUsage, "cannot read the token file: "+client.StripControl(errors.Unwrap(err).Error()))
		}
		token = strings.TrimSpace(string(b))
	}
	if token == "" {
		return nil, r.fail(client.ExitUsage, "no token: set AUTODEPLOY_TOKEN or use --token-file")
	}
	return r.newClient(cf, token)
}

func (r *ctlRun) newClient(cf *cmdFlags, token string) (*client.Client, int) {
	base := r.serverURL(cf)
	c, err := client.New(base, token)
	if err != nil {
		return nil, r.fail(client.ExitUsage, err.Error())
	}
	if u, perr := url.Parse(base); perr == nil && u.Scheme == "http" && !isLoopbackHost(u.Hostname()) {
		fmt.Fprintln(r.errw, "warning: the server URL is plain http on a non-loopback host; the token travels unencrypted")
	}
	return c, 0
}

func isLoopbackHost(h string) bool {
	return h == "localhost" || h == "::1" || strings.HasPrefix(h, "127.")
}

// ---- output ----

// sanitize removes terminal control sequences from every string the server sent.
func sanitize(v any) any {
	switch x := v.(type) {
	case string:
		return client.StripControl(x)
	case []any:
		for i := range x {
			x[i] = sanitize(x[i])
		}
	case map[string]any:
		for k := range x {
			x[k] = sanitize(x[k])
		}
	}
	return v
}

func encodeJSON(v any) []byte {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
	return buf.Bytes()
}

func (r *ctlRun) printJSON(v any) { _, _ = r.out.Write(encodeJSON(sanitize(v))) }

func str(o client.Obj, k string) string {
	s, _ := o[k].(string)
	return s
}

func boolOf(o client.Obj, k string) bool {
	b, _ := o[k].(bool)
	return b
}

func (r *ctlRun) printJob(job client.Obj, asJSON bool) {
	if asJSON {
		r.printJSON(job)
		return
	}
	line := fmt.Sprintf("job %s  %s  %s  %s", client.StripControl(str(job, "jobId")), client.StripControl(str(job, "appName")), client.StripControl(str(job, "tag")), client.StripControl(str(job, "status")))
	if c := str(job, "failureCode"); c != "" {
		line += " (" + client.StripControl(c) + ")"
	}
	if boolOf(job, "rolledBack") {
		line += "  rolled back"
	}
	fmt.Fprintln(r.out, line)
	for _, k := range []string{"phase", "hint", "errorMsg"} {
		if s := str(job, k); s != "" {
			fmt.Fprintf(r.out, "  %s: %s\n", k, client.StripControl(s))
		}
	}
}

// apiFail reports a failed call and returns its exit code. In --json mode the error body goes to
// stdout (it carries proposeWith for exit 4), otherwise a line goes to stderr.
func (r *ctlRun) apiFail(err error, asJSON bool) int {
	var ae *client.APIError
	var te *client.TransportError
	var ue *client.UnexpectedResponseError
	switch {
	case errors.As(err, &ae):
		if asJSON {
			if obj, ok := decodeBody(ae.Raw); ok {
				r.printJSON(obj)
			} else {
				r.printJSON(client.Obj{"status": "error", "httpStatus": ae.Status, "error": ae.Error()})
			}
		} else {
			fmt.Fprintf(r.errw, "error: %s\n", ae.Error())
			if ae.Hint != "" {
				fmt.Fprintf(r.errw, "hint: %s\n", client.StripControl(ae.Hint))
			}
			if ae.ActiveJobID != "" {
				fmt.Fprintf(r.errw, "active job: %s\n", client.StripControl(ae.ActiveJobID))
			}
			if len(ae.ProposeWith) > 0 {
				fmt.Fprintf(r.errw, "propose with: %s\n", client.StripControl(string(ae.ProposeWith)))
			}
			if ae.RetryAfter > 0 {
				fmt.Fprintf(r.errw, "retry after: %s\n", ae.RetryAfter)
			}
		}
		return client.ExitForAPIError(ae)
	case errors.As(err, &te):
		if asJSON {
			r.printJSON(client.Obj{"status": "error", "code": "unreachable", "error": te.Error()})
		} else {
			fmt.Fprintf(r.errw, "error: %s\n", te.Error())
		}
		return client.ExitInternal
	case errors.As(err, &ue):
		if asJSON {
			r.printJSON(client.Obj{"status": "error", "code": "unexpected_response", "error": ue.Error()})
		} else {
			fmt.Fprintf(r.errw, "error: %s\n", ue.Error())
		}
		return client.ExitInternal
	}
	fmt.Fprintf(r.errw, "error: %s\n", client.StripControl(err.Error()))
	return client.ExitInternal
}

func decodeBody(b []byte) (client.Obj, bool) {
	if len(b) == 0 {
		return nil, false
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var o client.Obj
	if dec.Decode(&o) != nil || o == nil {
		return nil, false
	}
	return o, true
}

// ---- apps ----

func (r *ctlRun) listApps(c *client.Client) ([]client.Obj, error) {
	obj, _, err := c.JSON(r.ctx, "GET", "/admin/api/v1/apps", nil, nil, nil)
	if err != nil {
		return nil, err
	}
	raw, _ := obj["apps"].([]any)
	apps := make([]client.Obj, 0, len(raw))
	for _, a := range raw {
		if m, ok := a.(map[string]any); ok {
			apps = append(apps, m)
		}
	}
	return apps, nil
}

// resolveApp turns an app id or name into the id.
func (r *ctlRun) resolveApp(c *client.Client, ref string) (string, error) {
	apps, err := r.listApps(c)
	if err != nil {
		return "", err
	}
	for _, a := range apps {
		if str(a, "id") == ref {
			return ref, nil
		}
	}
	for _, a := range apps {
		if str(a, "name") == ref {
			return str(a, "id"), nil
		}
	}
	return "", &client.APIError{Status: 404, Code: "not_found", Message: "no app with that id or name"}
}

func (r *ctlRun) cmdApps(args []string) int {
	cf := r.flags("apps")
	pos, ok := r.parse(cf, args)
	if !ok {
		return client.ExitUsage
	}
	if len(pos) != 0 {
		return r.fail(client.ExitUsage, "apps takes no arguments")
	}
	c, code := r.adminClient(cf)
	if c == nil {
		return code
	}
	obj, _, err := c.JSON(r.ctx, "GET", "/admin/api/v1/apps", nil, nil, nil)
	if err != nil {
		return r.apiFail(err, cf.asJSON)
	}
	if cf.asJSON {
		r.printJSON(obj)
		return client.ExitOK
	}
	apps, _ := obj["apps"].([]any)
	for _, a := range apps {
		m, _ := a.(map[string]any)
		state := "enabled"
		if e, present := m["enabled"].(bool); present && !e {
			state = "disabled"
		}
		last := client.StripControl(str(m, "lastDeployTag"))
		if s := client.StripControl(str(m, "lastJobStatus")); s != "" {
			last += " " + s
		}
		fmt.Fprintf(r.out, "%s  %s  %s  %s\n", client.StripControl(str(m, "name")), client.StripControl(str(m, "id")), state, strings.TrimSpace(last))
	}
	return client.ExitOK
}

func (r *ctlRun) cmdContext(args []string) int {
	cf := r.flags("context")
	pos, ok := r.parse(cf, args)
	if !ok {
		return client.ExitUsage
	}
	if len(pos) > 1 {
		return r.fail(client.ExitUsage, "usage: context [app]")
	}
	c, code := r.adminClient(cf)
	if c == nil {
		return code
	}
	path := "/admin/api/v1/context"
	if len(pos) == 1 {
		id, err := r.resolveApp(c, pos[0])
		if err != nil {
			return r.apiFail(err, cf.asJSON)
		}
		path = "/admin/api/v1/apps/" + url.PathEscape(id) + "/context"
	}
	obj, _, err := c.JSON(r.ctx, "GET", path, nil, nil, nil)
	if err != nil {
		return r.apiFail(err, cf.asJSON)
	}
	r.printJSON(obj) // a context is a document: the same indented JSON in both modes
	return client.ExitOK
}

// ---- jobs ----

func jobWaitPath(adminAPI bool, id string) string {
	if adminAPI {
		return "/admin/api/v1/jobs/" + url.PathEscape(id) + "/wait"
	}
	return "/deploy/v1/jobs/" + url.PathEscape(id) + "/wait"
}

// follow waits for a job to end and turns its outcome into the exit code.
func (r *ctlRun) follow(c *client.Client, waitPath string, timeout time.Duration, asJSON bool) int {
	job, timedOut, err := c.WaitJob(r.ctx, waitPath, timeout, ctlWaitPause)
	if err != nil {
		return r.apiFail(err, asJSON)
	}
	r.printJob(job, asJSON)
	if timedOut {
		fmt.Fprintf(r.errw, "error: timed out after %s waiting for job %s (status %s)\n", timeout, client.StripControl(str(job, "jobId")), client.StripControl(str(job, "status")))
		return client.ExitTimeout
	}
	return client.ExitForJob(job)
}

func waitTimeout(secs int) (time.Duration, bool) {
	if secs < 1 || secs > ctlMaxTimeout {
		return 0, false
	}
	return time.Duration(secs) * time.Second, true
}

func (r *ctlRun) cmdJob(args []string) int {
	cf := r.flags("job")
	wait := cf.fs.Bool("wait", false, "wait until the job ends")
	secs := cf.fs.Int("timeout", ctlDefaultTimeout, "seconds to wait")
	pos, ok := r.parse(cf, args)
	if !ok {
		return client.ExitUsage
	}
	if len(pos) != 1 {
		return r.fail(client.ExitUsage, "usage: job <jobId> [--wait] [--timeout <seconds>]")
	}
	timeout, tok := waitTimeout(*secs)
	if !tok {
		return r.fail(client.ExitUsage, "--timeout must be between 1 and "+strconv.Itoa(ctlMaxTimeout)+" seconds")
	}
	c, code := r.adminClient(cf)
	if c == nil {
		return code
	}
	if *wait {
		return r.follow(c, jobWaitPath(true, pos[0]), timeout, cf.asJSON)
	}
	job, _, err := c.JSON(r.ctx, "GET", "/admin/api/v1/jobs/"+url.PathEscape(pos[0]), nil, nil, nil)
	if err != nil {
		return r.apiFail(err, cf.asJSON)
	}
	r.printJob(job, cf.asJSON)
	if boolOf(job, "terminal") {
		return client.ExitForJob(job)
	}
	return client.ExitOK
}

func idempotencyHeader(key string) map[string]string {
	if key == "" {
		return nil
	}
	return map[string]string{"Idempotency-Key": key}
}

func (r *ctlRun) printQueued(obj client.Obj, asJSON bool) {
	if asJSON {
		r.printJSON(obj)
		return
	}
	fmt.Fprintf(r.out, "queued job %s  %s\n", client.StripControl(str(obj, "jobId")), client.StripControl(str(obj, "tag")))
}

func (r *ctlRun) cmdDeploy(args []string) int {
	cf := r.flags("deploy")
	wait := cf.fs.Bool("wait", false, "wait until the job ends")
	secs := cf.fs.Int("timeout", ctlDefaultTimeout, "seconds to wait")
	key := cf.fs.String("idempotency-key", "", "Idempotency-Key header")
	pos, ok := r.parse(cf, args)
	if !ok {
		return client.ExitUsage
	}
	timeout, tok := waitTimeout(*secs)
	if !tok {
		return r.fail(client.ExitUsage, "--timeout must be between 1 and "+strconv.Itoa(ctlMaxTimeout)+" seconds")
	}
	if *key != "" && !idempotencyKeyPattern.MatchString(*key) {
		return r.fail(client.ExitUsage, "--idempotency-key must be 1-128 characters of A-Z a-z 0-9 . _ : -")
	}
	switch len(pos) {
	case 1: // deploy <tag> with the webhook secret of the app (CI)
		return r.deployWithDeployToken(cf, pos[0], *wait, timeout, *key)
	case 2:
		return r.deployWithAdminToken(cf, pos[0], pos[1], *wait, timeout, *key)
	}
	return r.fail(client.ExitUsage, "usage: deploy <app> <tag> [--wait] [--timeout <seconds>]   or, with AUTODEPLOY_DEPLOY_TOKEN: deploy <tag> [--wait]")
}

func (r *ctlRun) deployWithAdminToken(cf *cmdFlags, appRef, tag string, wait bool, timeout time.Duration, key string) int {
	c, code := r.adminClient(cf)
	if c == nil {
		return code
	}
	id, err := r.resolveApp(c, appRef)
	if err != nil {
		return r.apiFail(err, cf.asJSON)
	}
	obj, _, err := c.JSON(r.ctx, "POST", "/admin/api/v1/apps/"+url.PathEscape(id)+"/deploy", nil, map[string]string{"tag": tag}, idempotencyHeader(key))
	if err != nil {
		var ae *client.APIError
		if wait && errors.As(err, &ae) && ae.Code == "duplicate" && ae.ActiveJobID != "" {
			// A deploy of this tag is already running: follow it; the exit code is the job's.
			return r.follow(c, jobWaitPath(true, ae.ActiveJobID), timeout, cf.asJSON)
		}
		return r.apiFail(err, cf.asJSON)
	}
	if !wait {
		r.printQueued(obj, cf.asJSON)
		return client.ExitOK
	}
	return r.follow(c, jobWaitPath(true, str(obj, "jobId")), timeout, cf.asJSON)
}

func (r *ctlRun) deployWithDeployToken(cf *cmdFlags, tag string, wait bool, timeout time.Duration, key string) int {
	secret := strings.TrimSpace(r.getenv("AUTODEPLOY_DEPLOY_TOKEN"))
	if secret == "" {
		return r.fail(client.ExitUsage, "deploy <tag> needs AUTODEPLOY_DEPLOY_TOKEN (the webhook secret of the app); with AUTODEPLOY_TOKEN use: deploy <app> <tag>")
	}
	c, code := r.newClient(cf, secret)
	if c == nil {
		return code
	}
	obj, _, err := c.JSON(r.ctx, "POST", "/webhook", nil, map[string]string{"tag": tag}, idempotencyHeader(key))
	if err != nil {
		return r.apiFail(err, cf.asJSON)
	}
	jobID := str(obj, "jobId")
	duplicate := str(obj, "status") == "duplicate"
	if !wait || jobID == "" {
		r.printQueued(obj, cf.asJSON)
		if duplicate {
			return client.ExitConflict
		}
		return client.ExitOK
	}
	return r.follow(c, jobWaitPath(false, jobID), timeout, cf.asJSON)
}

func (r *ctlRun) cmdPreflight(args []string) int {
	cf := r.flags("preflight")
	pos, ok := r.parse(cf, args)
	if !ok {
		return client.ExitUsage
	}
	if len(pos) != 2 {
		return r.fail(client.ExitUsage, "usage: preflight <app> <tag>")
	}
	c, code := r.adminClient(cf)
	if c == nil {
		return code
	}
	id, err := r.resolveApp(c, pos[0])
	if err != nil {
		return r.apiFail(err, cf.asJSON)
	}
	obj, _, err := c.JSON(r.ctx, "POST", "/admin/api/v1/apps/"+url.PathEscape(id)+"/deploy", url.Values{"dryRun": {"true"}}, map[string]string{"tag": pos[1]}, nil)
	if err != nil {
		return r.apiFail(err, cf.asJSON)
	}
	if cf.asJSON {
		r.printJSON(obj)
	} else {
		checks, _ := obj["checks"].([]any)
		for _, ch := range checks {
			m, _ := ch.(map[string]any)
			mark := "ok  "
			if !boolOf(m, "ok") {
				mark = "FAIL"
			}
			line := fmt.Sprintf("%s %s", mark, client.StripControl(str(m, "name")))
			if h := str(m, "hint"); h != "" {
				line += ": " + client.StripControl(h)
			}
			fmt.Fprintln(r.out, line)
		}
	}
	if !boolOf(obj, "ok") {
		return client.ExitUsage
	}
	return client.ExitOK
}

func (r *ctlRun) cmdRollback(args []string) int {
	cf := r.flags("rollback")
	reason := cf.fs.String("reason", "", "why (recorded in the audit trail)")
	wait := cf.fs.Bool("wait", false, "wait until the job ends")
	secs := cf.fs.Int("timeout", ctlDefaultTimeout, "seconds to wait")
	key := cf.fs.String("idempotency-key", "", "Idempotency-Key header")
	pos, ok := r.parse(cf, args)
	if !ok {
		return client.ExitUsage
	}
	if len(pos) != 2 || strings.TrimSpace(*reason) == "" || len(*reason) > 500 {
		return r.fail(client.ExitUsage, "usage: rollback <app> <previous|tag> --reason <1-500 characters> [--wait] [--timeout <seconds>]")
	}
	timeout, tok := waitTimeout(*secs)
	if !tok {
		return r.fail(client.ExitUsage, "--timeout must be between 1 and "+strconv.Itoa(ctlMaxTimeout)+" seconds")
	}
	if *key != "" && !idempotencyKeyPattern.MatchString(*key) {
		return r.fail(client.ExitUsage, "--idempotency-key must be 1-128 characters of A-Z a-z 0-9 . _ : -")
	}
	c, code := r.adminClient(cf)
	if c == nil {
		return code
	}
	id, err := r.resolveApp(c, pos[0])
	if err != nil {
		return r.apiFail(err, cf.asJSON)
	}
	obj, _, err := c.JSON(r.ctx, "POST", "/admin/api/v1/apps/"+url.PathEscape(id)+"/rollback", nil,
		map[string]string{"target": pos[1], "reason": *reason}, idempotencyHeader(*key))
	if err != nil {
		return r.apiFail(err, cf.asJSON)
	}
	if !*wait {
		r.printQueued(obj, cf.asJSON)
		return client.ExitOK
	}
	return r.follow(c, jobWaitPath(true, str(obj, "jobId")), timeout, cf.asJSON)
}

// ---- logs and diagnose ----

// tailBytes keeps the end of s (the newest lines) within max bytes, cut at a line start.
func tailBytes(s string, limit int) (string, bool) {
	if len(s) <= limit {
		return s, false
	}
	t := s[len(s)-limit:]
	if i := strings.IndexByte(t, '\n'); i >= 0 && i+1 < len(t) {
		t = t[i+1:]
	}
	return strings.ToValidUTF8(t, ""), true
}

// capLogJSON shrinks the log until the whole JSON output fits limit bytes.
func capLogJSON(obj client.Obj, field string, text string, limit int) []byte {
	cut := false
	t, c := tailBytes(text, limit)
	cut = c
	for {
		obj[field] = t
		if cut {
			obj["truncated"] = true
		}
		out := encodeJSON(sanitize(obj))
		if len(out) <= limit || len(t) == 0 {
			return out
		}
		over := len(out) - limit
		t, _ = tailBytes(t, max(len(t)-over-16, 0))
		cut = true
	}
}

func (r *ctlRun) cmdLogs(args []string) int {
	cf := r.flags("logs")
	app := cf.fs.String("app", "", "app whose service log to read")
	lines := cf.fs.String("lines", "", "number of lines (service log)")
	maxBytes := cf.fs.Int("max-bytes", ctlDefaultMaxBytes, "most bytes of log to print")
	pos, ok := r.parse(cf, args)
	if !ok {
		return client.ExitUsage
	}
	if (len(pos) == 1) == (*app != "") || len(pos) > 1 {
		return r.fail(client.ExitUsage, "usage: logs <jobId>   or   logs --app <app> [--lines <n>]")
	}
	if *maxBytes < 256 || *maxBytes > client.MaxResponseBytes {
		return r.fail(client.ExitUsage, "--max-bytes must be between 256 and "+strconv.Itoa(client.MaxResponseBytes))
	}
	if *lines != "" {
		if n, err := strconv.Atoi(*lines); err != nil || n < 1 || n > 5000 {
			return r.fail(client.ExitUsage, "--lines must be between 1 and 5000")
		}
	}
	c, code := r.adminClient(cf)
	if c == nil {
		return code
	}
	var path string
	var q url.Values
	if len(pos) == 1 {
		path = "/admin/api/v1/jobs/" + url.PathEscape(pos[0]) + "/logs"
	} else {
		id, err := r.resolveApp(c, *app)
		if err != nil {
			return r.apiFail(err, cf.asJSON)
		}
		path = "/admin/api/v1/apps/" + url.PathEscape(id) + "/logs"
		if *lines != "" {
			q = url.Values{"lines": {*lines}}
		}
	}
	obj, _, err := c.JSON(r.ctx, "GET", path, q, nil, nil)
	if err != nil {
		return r.apiFail(err, cf.asJSON)
	}
	text := client.StripControl(str(obj, "log"))
	serverCut := boolOf(obj, "truncated")
	if cf.asJSON {
		res := client.Obj{}
		if serverCut {
			res["truncated"] = true
		}
		_, _ = r.out.Write(capLogJSON(res, "log", text, *maxBytes))
		return client.ExitOK
	}
	t, cut := tailBytes(text, *maxBytes)
	_, _ = io.WriteString(r.out, t)
	if t != "" && !strings.HasSuffix(t, "\n") {
		fmt.Fprintln(r.out)
	}
	if cut || serverCut {
		fmt.Fprintf(r.errw, "note: the log is truncated; only the newest %d bytes are shown (--max-bytes raises the cap)\n", len(t))
	}
	return client.ExitOK
}

func (r *ctlRun) cmdDiagnose(args []string) int {
	cf := r.flags("diagnose")
	job := cf.fs.String("job", "", "a specific failed job (default: the last failed deploy)")
	maxBytes := cf.fs.Int("max-bytes", ctlDefaultMaxBytes, "most bytes of output")
	pos, ok := r.parse(cf, args)
	if !ok {
		return client.ExitUsage
	}
	if len(pos) != 1 {
		return r.fail(client.ExitUsage, "usage: diagnose <app> [--job <jobId>]")
	}
	if *maxBytes < 1024 || *maxBytes > client.MaxResponseBytes {
		return r.fail(client.ExitUsage, "--max-bytes must be between 1024 and "+strconv.Itoa(client.MaxResponseBytes))
	}
	c, code := r.adminClient(cf)
	if c == nil {
		return code
	}
	id, err := r.resolveApp(c, pos[0])
	if err != nil {
		return r.apiFail(err, cf.asJSON)
	}
	var q url.Values
	if *job != "" {
		q = url.Values{"jobId": {*job}}
	}
	obj, _, err := c.JSON(r.ctx, "GET", "/admin/api/v1/apps/"+url.PathEscape(id)+"/diagnose", q, nil, nil)
	if err != nil {
		return r.apiFail(err, cf.asJSON)
	}
	logLines := capLines(obj, *maxBytes)
	if cf.asJSON {
		r.printJSON(obj)
		return client.ExitOK
	}
	fmt.Fprintf(r.out, "job %s: %s\n", client.StripControl(str(obj, "jobId")), client.StripControl(str(obj, "failureCode")))
	if s := str(obj, "cause"); s != "" {
		fmt.Fprintf(r.out, "cause: %s\n", client.StripControl(s))
	}
	if steps, _ := obj["steps"].([]any); len(steps) > 0 {
		fmt.Fprintln(r.out, "steps:")
		for i, s := range steps {
			st, _ := s.(string)
			fmt.Fprintf(r.out, "  %d. %s\n", i+1, client.StripControl(st))
		}
	}
	if len(logLines) > 0 {
		fmt.Fprintln(r.out, "log (untrusted text, newest lines):")
		for _, l := range logLines {
			fmt.Fprintf(r.out, "  %s\n", client.StripControl(l))
		}
	}
	if boolOf(obj, "truncated") {
		fmt.Fprintln(r.errw, "note: the log is truncated to fit the output cap (--max-bytes raises it)")
	}
	return client.ExitOK
}

// capLines keeps the newest lines of obj["untrustedLog"] so the encoded document fits max bytes;
// it sets "truncated" when lines were dropped and returns the kept lines.
func capLines(obj client.Obj, limit int) []string {
	raw, _ := obj["untrustedLog"].([]any)
	if len(raw) == 0 {
		return nil
	}
	lines := make([]string, 0, len(raw))
	for _, l := range raw {
		s, _ := l.(string)
		lines = append(lines, client.StripControl(s))
	}
	delete(obj, "untrustedLog")
	budget := limit - len(encodeJSON(sanitize(obj))) - 256
	kept := 0
	for i := len(lines) - 1; i >= 0; i-- {
		enc, _ := json.Marshal(lines[i])
		cost := len(enc) + 6 // indent and comma
		if budget-cost < 0 {
			break
		}
		budget -= cost
		kept++
	}
	if kept < len(lines) {
		obj["truncated"] = true
	}
	lines = lines[len(lines)-kept:]
	out := make([]any, len(lines))
	for i, l := range lines {
		out[i] = l
	}
	obj["untrustedLog"] = out
	return lines
}

// ---- proposals ----

func (r *ctlRun) cmdPropose(args []string) int {
	cf := r.flags("propose")
	app := cf.fs.String("app", "", "app the action is about")
	reason := cf.fs.String("reason", "", "why (shown to the approver as untrusted text)")
	params := cf.fs.String("params", "", "parameters of the action as a JSON object")
	paramsFile := cf.fs.String("params-file", "", "file holding the parameters as a JSON object")
	pos, ok := r.parse(cf, args)
	if !ok {
		return client.ExitUsage
	}
	if len(pos) != 1 || strings.TrimSpace(*reason) == "" || len(*reason) > 1000 {
		return r.fail(client.ExitUsage, "usage: propose <action> --reason <1-1000 characters> [--app <app>] [--params <json> | --params-file <file>]")
	}
	raw := *params
	if *paramsFile != "" {
		if raw != "" {
			return r.fail(client.ExitUsage, "use --params or --params-file, not both")
		}
		b, err := os.ReadFile(*paramsFile)
		if err != nil {
			return r.fail(client.ExitUsage, "cannot read the params file: "+client.StripControl(errors.Unwrap(err).Error()))
		}
		raw = string(b)
	}
	p := map[string]any{}
	if strings.TrimSpace(raw) != "" {
		dec := json.NewDecoder(strings.NewReader(raw))
		dec.UseNumber()
		if err := dec.Decode(&p); err != nil || p == nil {
			return r.fail(client.ExitUsage, "the parameters are not a JSON object")
		}
	}
	c, code := r.adminClient(cf)
	if c == nil {
		return code
	}
	body := map[string]any{"action": pos[0], "params": p, "reason": *reason}
	if *app != "" {
		id, err := r.resolveApp(c, *app)
		if err != nil {
			return r.apiFail(err, cf.asJSON)
		}
		body["appId"] = id
	}
	obj, _, err := c.JSON(r.ctx, "POST", "/admin/api/v1/proposals", nil, body, nil)
	if err != nil {
		return r.apiFail(err, cf.asJSON)
	}
	r.printProposal(obj, cf.asJSON)
	return client.ExitOK
}

func (r *ctlRun) cmdProposal(args []string) int {
	cf := r.flags("proposal")
	pos, ok := r.parse(cf, args)
	if !ok {
		return client.ExitUsage
	}
	if len(pos) != 1 {
		return r.fail(client.ExitUsage, "usage: proposal <proposalId>")
	}
	c, code := r.adminClient(cf)
	if c == nil {
		return code
	}
	obj, _, err := c.JSON(r.ctx, "GET", "/admin/api/v1/proposals/"+url.PathEscape(pos[0]), nil, nil, nil)
	if err != nil {
		return r.apiFail(err, cf.asJSON)
	}
	r.printProposal(obj, cf.asJSON)
	return client.ExitOK
}

func (r *ctlRun) printProposal(p client.Obj, asJSON bool) {
	if asJSON {
		r.printJSON(p)
		return
	}
	fmt.Fprintf(r.out, "proposal %s  %s  %s  (%s)\n", client.StripControl(str(p, "proposalId")), client.StripControl(str(p, "action")), client.StripControl(str(p, "status")), client.StripControl(str(p, "class")))
	if s := str(p, "summary"); s != "" {
		fmt.Fprintf(r.out, "  %s\n", client.StripControl(s))
	}
	if u := str(p, "approveUrl"); u != "" {
		fmt.Fprintf(r.out, "  approve (owner, in the dashboard): %s\n", client.StripControl(u))
	}
}
