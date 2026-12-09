package llmstxt

import (
	"net/http"
	"runtime"
	"strings"
	"testing"

	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/ut"
	"github.com/izzamoe/auto-deploy/internal/deploy"
	"github.com/izzamoe/auto-deploy/internal/mcp"
)

func newTestEngine(t *testing.T) *server.Hertz {
	t.Helper()
	h := server.New(server.WithHostPorts("127.0.0.1:0"))
	RegisterRoutesHertz(h)
	return h
}

func TestRoutesServePlainTextWithoutAuth(t *testing.T) {
	engine := newTestEngine(t)

	for _, path := range []string{"/llms.txt", "/llms-full.txt"} {
		w := ut.PerformRequest(engine.Engine, http.MethodGet, path, nil)
		resp := w.Result()

		if resp.StatusCode() != http.StatusOK {
			t.Fatalf("%s: status = %d, want %d", path, resp.StatusCode(), http.StatusOK)
		}
		if got := string(resp.Header.ContentType()); got != contentType {
			t.Errorf("%s: Content-Type = %q, want %q", path, got, contentType)
		}
		if len(resp.Body()) == 0 {
			t.Errorf("%s: empty body", path)
		}
		if got := string(resp.Header.Peek("Cache-Control")); got != "public, max-age=3600" {
			t.Errorf("%s: Cache-Control = %q", path, got)
		}
	}
}

// 003 Q (FR-059, T102): an agent that asks for markdown gets it with the markdown media type; every
// other Accept keeps the plain text of v1.18.0.
func TestAcceptMarkdownNegotiatesTheContentType(t *testing.T) {
	engine := newTestEngine(t)
	cases := map[string]string{
		"":                                   contentType,
		"*/*":                                contentType,
		"text/plain":                         contentType,
		"text/markdown":                      markdownContentType,
		"text/markdown, text/plain;q=0.5":    markdownContentType,
		"application/json, text/markdown":    markdownContentType,
		"text/markdown;q=0":                  contentType,
		"text/html, text/*;q=0.1":            contentType,
		"TEXT/MARKDOWN; charset=utf-8":       markdownContentType,
		"application/json":                   contentType,
		"text/markdownish, application/json": contentType,
	}
	for accept, want := range cases {
		for _, path := range []string{"/llms.txt", "/llms-full.txt"} {
			var hs []ut.Header
			if accept != "" {
				hs = append(hs, ut.Header{Key: "Accept", Value: accept})
			}
			resp := ut.PerformRequest(engine.Engine, http.MethodGet, path, nil, hs...).Result()
			if got := string(resp.Header.ContentType()); got != want {
				t.Errorf("%s with Accept %q: Content-Type = %q, want %q", path, accept, got, want)
			}
			if got := string(resp.Header.Peek("Vary")); !strings.Contains(got, "Accept") {
				t.Errorf("%s with Accept %q: Vary = %q, want Accept in it (a cache must not mix the two)", path, accept, got)
			}
			if len(resp.Body()) == 0 {
				t.Errorf("%s with Accept %q: empty body", path, accept)
			}
		}
	}
}

func TestAgentOperationsGuideIsServedAsMarkdown(t *testing.T) {
	engine := newTestEngine(t)
	resp := ut.PerformRequest(engine.Engine, http.MethodGet, "/llms/07-agent-operations.md", nil).Result()
	if resp.StatusCode() != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode())
	}
	if got := string(resp.Header.ContentType()); got != markdownContentType {
		t.Errorf("Content-Type = %q, want %q", got, markdownContentType)
	}
	body := string(resp.Body())
	if !strings.HasPrefix(body, "# ") || !strings.Contains(body, "autodeploy_get_context") || !strings.Contains(body, "/mcp") {
		t.Errorf("the guide does not look like the agent operations guide: %.200q", body)
	}
	if got := string(resp.Header.Peek("X-Content-Type-Options")); got != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q", got)
	}
	if string(AgentOperations()) != body {
		t.Error("AgentOperations() differs from what is served")
	}
}

func TestFullDocumentNamesEveryMCPTool(t *testing.T) {
	full := string(Full())
	for _, e := range mcp.Catalog() {
		if !strings.Contains(full, "`"+e.Name+"`") {
			t.Errorf("llms-full.txt does not list the tool %s", e.Name)
		}
	}
}

func TestVersionPlaceholderIsSubstituted(t *testing.T) {
	for name, body := range map[string][]byte{"llms.txt": Index(), "llms-full.txt": Full()} {
		if strings.Contains(string(body), versionPlaceholder) {
			t.Errorf("%s still contains the raw %s placeholder", name, versionPlaceholder)
		}
		if !strings.Contains(string(body), "Version: "+Version) {
			t.Errorf("%s does not report the build version %q", name, Version)
		}
	}
}

// The placeholder tokens are declared twice — in cmd/llmsgen, which writes them,
// and here, where they are replaced. A typo in either set would ship a document
// telling an agent to build for GOARCH="{{GOARCH}}". Catch every unresolved token
// rather than only the ones this package knows about.
func TestNoPlaceholderSurvivesRendering(t *testing.T) {
	for name, body := range map[string][]byte{"llms.txt": Index(), "llms-full.txt": Full()} {
		s := string(body)
		for i := 0; i+1 < len(s); i++ {
			if s[i] != '{' || s[i+1] != '{' {
				continue
			}
			// `${{ ... }}` is a GitHub Actions expression in the workflow
			// examples and must survive verbatim — it is not our placeholder.
			if i > 0 && s[i-1] == '$' {
				continue
			}
			t.Errorf("%s contains an unresolved placeholder near: %q", name, s[i:min(i+40, len(s))])
		}
	}
}

// An agent builds against whatever architecture these documents report, so the
// reported value must be the one the server actually runs as.
func TestHostSectionReportsTheRunningPlatform(t *testing.T) {
	unameArch, rustTarget := archAliases(runtime.GOARCH)
	for name, body := range map[string][]byte{"llms.txt": Index(), "llms-full.txt": Full()} {
		for _, want := range []string{
			"| GOOS | `" + runtime.GOOS + "` |",
			"| GOARCH | `" + runtime.GOARCH + "` |",
			unameArch,
			rustTarget,
			"GOOS=" + runtime.GOOS + " GOARCH=" + runtime.GOARCH,
		} {
			if !strings.Contains(string(body), want) {
				t.Errorf("%s does not report %q", name, want)
			}
		}
	}
}

func TestArchAliases(t *testing.T) {
	tests := []struct {
		goarch, wantUname, wantRust string
	}{
		{"amd64", "x86_64", "x86_64-unknown-linux-gnu"},
		{"arm64", "aarch64", "aarch64-unknown-linux-gnu"},
	}
	for _, tc := range tests {
		uname, rust := archAliases(tc.goarch)
		if uname != tc.wantUname || rust != tc.wantRust {
			t.Errorf("archAliases(%q) = (%q, %q), want (%q, %q)", tc.goarch, uname, rust, tc.wantUname, tc.wantRust)
		}
	}

	// An unsupported host must not be handed an invented target triple that would
	// fail confusingly inside cargo.
	if _, rust := archAliases("riscv64"); !strings.Contains(rust, "unsupported") {
		t.Errorf("archAliases(riscv64) invented a Rust target: %q", rust)
	}
}

// The llms.txt convention requires an H1 title followed by a blockquote summary;
// agents fetching the file rely on that shape to identify the project.
func TestIndexFollowsLLMsTxtShape(t *testing.T) {
	lines := strings.Split(strings.TrimSpace(string(Index())), "\n")
	if len(lines) < 3 {
		t.Fatalf("llms.txt is only %d lines", len(lines))
	}
	if !strings.HasPrefix(lines[0], "# ") {
		t.Errorf("first line = %q, want an H1 heading", lines[0])
	}
	if !strings.HasPrefix(lines[2], "> ") {
		t.Errorf("third line = %q, want a blockquote summary", lines[2])
	}
}

func TestIndexAdvertisesTheWebhookAndFullDocument(t *testing.T) {
	index := string(Index())
	for _, want := range []string{"/webhook", "/llms-full.txt", "| Method | Path | Auth |"} {
		if !strings.Contains(index, want) {
			t.Errorf("llms.txt does not mention %q", want)
		}
	}
}

// The generated content is what an agent will act on, so a stale route table is a
// correctness bug. This asserts the generator captured the endpoints it serves.
func TestFullDocumentCarriesCuratedSectionsAndRoutes(t *testing.T) {
	full := string(Full())
	for _, want := range []string{
		"Read this first",
		"Artifact contract",
		"The pipeline to generate",
		"Webhook reference",
		"Failure symptoms and their causes",
		"HTTP endpoints (generated from source)",
		"| POST | `/webhook` | bearer token |",
		"| GET | `/admin/api/v1/apps` | admin session |",
	} {
		if !strings.Contains(full, want) {
			t.Errorf("llms-full.txt does not contain %q", want)
		}
	}
}

// The whole point of the index is to put the pipeline-relevant contract in front of
// an agent. Roughly fifty admin routes would bury the one endpoint CI can call, so
// the index must stay free of them.
func TestIndexOmitsAdminRoutes(t *testing.T) {
	for line := range strings.SplitSeq(string(Index()), "\n") {
		if strings.HasPrefix(line, "| ") && strings.Contains(line, "`/admin") {
			t.Errorf("index leaked an admin route into the endpoint table: %s", line)
		}
	}
}

// These are the constraints enforced in internal/deploy. An agent that does not see
// them here will publish an archive or a mis-sized asset and the deploy fails after
// the pipeline has already gone green.
func TestFullDocumentStatesTheArtifactConstraints(t *testing.T) {
	full := string(Full())
	for _, want := range []string{
		"ELF",
		"100 MiB",
		"releases/download/{tag}/{artifact",
		"chmod 0755",
		"GOOS=linux",
	} {
		if !strings.Contains(full, want) {
			t.Errorf("llms-full.txt does not state the artifact constraint %q", want)
		}
	}
}

// TestTroubleshootingNamesOnlyRealFailureCodes keeps the troubleshooting section honest: every
// failureCode it puts in a table cell exists in the closed enum, and the claims that went stale
// (a fixed 30 s window, Restart=always, an architecture mismatch that installs) are gone.
func TestTroubleshootingNamesOnlyRealFailureCodes(t *testing.T) {
	known := map[string]bool{}
	for _, c := range deploy.AllFailureCodes() {
		known[c] = true
	}
	full := string(Full())
	start := strings.Index(full, "| `failureCode` | Cause |")
	if start < 0 {
		t.Fatal("troubleshooting table with a failureCode column is missing")
	}
	table := full[start:]
	if end := strings.Index(table, "\n\n"); end >= 0 {
		table = table[:end]
	}
	rows := 0
	for _, line := range strings.Split(table, "\n")[2:] {
		cell := strings.SplitN(strings.TrimPrefix(line, "| "), " | ", 2)[0]
		for _, part := range strings.Split(cell, "/") {
			code := strings.Trim(strings.TrimSpace(part), "`")
			if !known[code] {
				t.Errorf("troubleshooting names failure code %q that does not exist", code)
			}
			rows++
		}
	}
	if rows < 15 {
		t.Errorf("only %d failure codes documented, want at least 15", rows)
	}
	for _, stale := range []string{
		"Restart=always`",
		"installs\n   fine, then fails to execute",
		"more than about 30 seconds",
		"within 30 seconds, restarted itself",
	} {
		if strings.Contains(full, stale) {
			t.Errorf("stale claim still in the guide: %q", stale)
		}
	}
	for _, want := range []string{"artifact_arch_mismatch", "Restart=on-failure", "startupTimeoutSec", "soakSec"} {
		if !strings.Contains(full, want) {
			t.Errorf("guide does not mention %q", want)
		}
	}
}

// Publishing per-application secrets would turn a documentation endpoint into a
// credential leak, so guard the obvious markers.
func TestPublishedContentCarriesNoSecrets(t *testing.T) {
	body := strings.ToLower(string(Full()) + string(Index()))
	for _, forbidden := range []string{"your-secret-token-here", "admin_password=", "ghp_"} {
		if strings.Contains(body, forbidden) {
			t.Errorf("published llms content contains %q", forbidden)
		}
	}
}

// specs/003: an agent writing a GitLab pipeline must learn the provider switch, that
// the URL comes from the GitLab Releases API, that the link name must equal the
// artifact name byte for byte, and the three calls in order.
func TestFullDocumentDescribesTheGitLabProvider(t *testing.T) {
	full := string(Full())
	for _, want := range []string{
		"GitLab releases (provider = gitlab)",
		"resolved through the GitLab Releases API",
		"byte for byte",
		"/api/v4/projects/{url-encoded project path}/releases/{url-encoded tag}",
		"/packages/generic/",
		"/projects/:id/releases",
		`"link_type": "package"`,
		"assets.links",
		"GITLAB_TOKEN",
		"GITLAB_BASE_URL",
		"GOARCH=arm64",
	} {
		if !strings.Contains(full, want) {
			t.Errorf("llms-full.txt does not describe the GitLab provider: missing %q", want)
		}
	}
	if !strings.Contains(string(Index()), "GitLab releases (provider = gitlab)") {
		t.Error("llms.txt does not list the GitLab section")
	}
}
