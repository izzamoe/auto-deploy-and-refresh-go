// Package manifest is the auto-deploy.yaml version 1 manifest (003 L, FR-048, FR-055): an app
// described as a file an agent can propose and a human can review. Parse reads and validates a
// manifest; Plan compares it with the stored state and classifies every difference as safe or
// requires_approval. The package changes nothing: applying a plan is internal/ops.
//
// Format (version 1). An absent field means "unchanged" for an existing app (RN5: write the
// fields you care about explicitly); every field of a new app that the service cannot run
// without is required (Plan reports them).
//
//	version: 1
//	app:
//	  id: <app id>            # optional; when given it must be the app the plan is made for
//	  name: web-api           # the app is found by id or name; a new app needs the name
//	  serviceName: web-api.service
//	  binaryPath: /opt/web-api/web-api
//	  githubRepo: owner/repo   # the repo path: group[/subgroup...]/project for gitlab
//	  provider: github        # optional: github (default for a new app) or gitlab; absent = unchanged
//	  artifactName: web-api-linux
//	  runAsUser: svc-web
//	  hardening: true
//	  healthUrl: http://127.0.0.1:8080/healthz
//	  requireDigest: true
//	  enabled: true
//	  startupTimeoutSec: 30   # 5..300
//	  soakSec: 0              # 0..600
//	  args: ["--port=8080"]   # the whole list
//	  env:                    # the non-secret variables, declared as a whole
//	    - {name: LOG_LEVEL, value: info}
//	    - {name: DB_PASSWORD, secret: true}   # a secret is only named, never valued
//
// A literal secret never enters a manifest (FR-055): a variable marked secret that carries a
// value, a value under a name that looks like a credential, and a value that looks like a
// credential are all refused, and no error ever repeats a value from the manifest.
package manifest

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"

	yaml "go.yaml.in/yaml/v4"

	"github.com/izzamoe/auto-deploy/internal/deploy"
	"github.com/izzamoe/auto-deploy/internal/redact"
	"github.com/izzamoe/auto-deploy/internal/store"
)

// Version is the only manifest version this release reads.
const Version = 1

// MaxBytes is the largest manifest accepted (contracts: YAML <= 64 KiB).
const MaxBytes = 64 * 1024

// Error is one problem found in a manifest. Field is the path in the manifest ("" for the
// document as a whole); Message never contains a value from the manifest.
type Error struct {
	Field   string `json:"field,omitempty"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Error codes of this package (the REST layer sends them as the field error code).
const (
	CodeInvalidYAML       = "invalid_yaml"
	CodeTooLarge          = "too_large"
	CodeUnsupportedVer    = "unsupported_version"
	CodeUnknownField      = "unknown_field"
	CodeAppRequired       = "app_required"
	CodeYAMLAlias         = "yaml_alias"
	CodeMultipleDocuments = "multiple_documents"
	CodeValidationFailed  = "validation_failed"
	CodeSecretInManifest  = "secret_in_manifest"
	CodeDuplicateEnv      = "duplicate_env"
	CodeMissingField      = "missing_field"
)

// Manifest is a parsed, validated manifest.
type Manifest struct {
	Version int     `yaml:"version"`
	App     AppSpec `yaml:"app"`
}

// AppSpec is the app section. A nil pointer is an absent field ("unchanged").
type AppSpec struct {
	ID                string     `yaml:"id"`
	Name              string     `yaml:"name"`
	ServiceName       *string    `yaml:"serviceName"`
	BinaryPath        *string    `yaml:"binaryPath"`
	GithubRepo        *string    `yaml:"githubRepo"`
	Provider          *string    `yaml:"provider"` // PR #4: github (default) or gitlab
	ArtifactName      *string    `yaml:"artifactName"`
	RunAsUser         *string    `yaml:"runAsUser"`
	Hardening         *bool      `yaml:"hardening"`
	HealthURL         *string    `yaml:"healthUrl"`
	RequireDigest     *bool      `yaml:"requireDigest"`
	Enabled           *bool      `yaml:"enabled"`
	StartupTimeoutSec *int       `yaml:"startupTimeoutSec"`
	SoakSec           *int       `yaml:"soakSec"`
	Args              *[]string  `yaml:"args"`
	Env               *[]EnvItem `yaml:"env"`
}

// EnvItem is one environment variable. A secret has no value; a non-secret has one.
type EnvItem struct {
	Name   string  `yaml:"name"`
	Value  *string `yaml:"value"`
	Secret bool    `yaml:"secret"`
	// ExplicitSecret is true when the manifest wrote "secret:" at all (secret: false is the
	// author's statement that the value is not a credential, whatever the name looks like).
	ExplicitSecret bool `yaml:"-"`
}

var (
	appKeys  = []string{"id", "name", "serviceName", "binaryPath", "githubRepo", "provider", "artifactName", "runAsUser", "hardening", "healthUrl", "requireDigest", "enabled", "startupTimeoutSec", "soakSec", "args", "env"}
	envKeys  = []string{"name", "value", "secret"}
	rootKeys = []string{"version", "app"}
	lineRe   = regexp.MustCompile(`line (\d+)`)
)

// Parse reads a manifest. It returns the manifest, or nil and at least one Error.
func Parse(data []byte) (*Manifest, []Error) {
	if len(data) > MaxBytes {
		return nil, []Error{{Code: CodeTooLarge, Message: fmt.Sprintf("the manifest is larger than %d bytes", MaxBytes)}}
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, []Error{{Code: CodeInvalidYAML, Message: "the manifest is empty"}}
	}

	// Pass 1: the document as a tree: one document, no anchors or aliases, only known keys.
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var root yaml.Node
	if err := dec.Decode(&root); err != nil {
		return nil, []Error{{Code: CodeInvalidYAML, Message: "the manifest is not valid YAML" + lineOf(err)}}
	}
	var second yaml.Node
	if err := dec.Decode(&second); !errors.Is(err, io.EOF) {
		return nil, []Error{{Code: CodeMultipleDocuments, Message: "a manifest is a single YAML document"}}
	}
	if errs := walkTree(&root); len(errs) > 0 {
		return nil, errs
	}
	doc := &root
	if doc.Kind == yaml.DocumentNode && len(doc.Content) == 1 {
		doc = doc.Content[0]
	}
	if doc.Kind != yaml.MappingNode {
		return nil, []Error{{Code: CodeInvalidYAML, Message: "the manifest must be a mapping with version and app"}}
	}
	if errs := unknownKeys(doc, "", rootKeys); len(errs) > 0 {
		return nil, errs
	}
	var appNode *yaml.Node
	for i := 0; i+1 < len(doc.Content); i += 2 {
		if doc.Content[i].Value == "app" {
			appNode = doc.Content[i+1]
		}
	}
	var errs []Error
	if appNode != nil && appNode.Kind == yaml.MappingNode {
		errs = append(errs, unknownKeys(appNode, "app", appKeys)...)
		for i := 0; i+1 < len(appNode.Content); i += 2 {
			if appNode.Content[i].Value == "env" && appNode.Content[i+1].Kind == yaml.SequenceNode {
				for j, item := range appNode.Content[i+1].Content {
					if item.Kind == yaml.MappingNode {
						errs = append(errs, unknownKeys(item, "app.env["+strconv.Itoa(j)+"]", envKeys)...)
					}
				}
			}
		}
	}
	if len(errs) > 0 {
		return nil, errs
	}

	// Pass 2: the typed manifest. KnownFields is the backstop of the tree check above.
	strict := yaml.NewDecoder(bytes.NewReader(data))
	strict.KnownFields(true)
	var m Manifest
	if err := strict.Decode(&m); err != nil {
		// The library message repeats the value it could not read; only the line is kept.
		return nil, []Error{{Code: CodeInvalidYAML, Message: "a field has the wrong type or an unknown name" + lineOf(err)}}
	}
	markExplicitSecret(&m, appNode)

	if m.Version != Version {
		return nil, []Error{{Field: "version", Code: CodeUnsupportedVer, Message: "version must be 1"}}
	}
	if appNode == nil || (m.App.ID == "" && m.App.Name == "") {
		return nil, []Error{{Field: "app", Code: CodeAppRequired, Message: "app.id or app.name is required"}}
	}
	if errs := validate(&m); len(errs) > 0 {
		return nil, errs
	}
	return &m, nil
}

// lineOf adds " (line N)" when the library error names a line.
func lineOf(err error) string {
	if m := lineRe.FindStringSubmatch(err.Error()); m != nil {
		return " (line " + m[1] + ")"
	}
	return ""
}

// walkTree refuses anchors and aliases (they can multiply a document into a huge one and
// hide a value from review).
func walkTree(n *yaml.Node) []Error {
	if n.Kind == yaml.AliasNode || n.Anchor != "" {
		return []Error{{Code: CodeYAMLAlias, Message: "anchors and aliases are not allowed in a manifest (line " + strconv.Itoa(n.Line) + ")"}}
	}
	for _, c := range n.Content {
		if errs := walkTree(c); len(errs) > 0 {
			return errs
		}
	}
	return nil
}

func unknownKeys(m *yaml.Node, prefix string, allowed []string) []Error {
	var errs []Error
	for i := 0; i+1 < len(m.Content); i += 2 {
		k := m.Content[i]
		ok := false
		for _, a := range allowed {
			if k.Value == a {
				ok = true
			}
		}
		if ok {
			continue
		}
		path := k.Value
		if prefix != "" {
			path = prefix + "." + k.Value
		}
		errs = append(errs, Error{Field: cleanPath(path), Code: CodeUnknownField, Message: "unknown field (line " + strconv.Itoa(k.Line) + ")"})
	}
	return errs
}

// cleanPath keeps a field path printable: a key is author text, so it is cut and stripped.
func cleanPath(p string) string {
	p = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, p)
	if len(p) > 80 {
		p = p[:80]
	}
	return p
}

func markExplicitSecret(m *Manifest, appNode *yaml.Node) {
	if m.App.Env == nil || appNode == nil {
		return
	}
	for i := 0; i+1 < len(appNode.Content); i += 2 {
		if appNode.Content[i].Value != "env" {
			continue
		}
		for j, item := range appNode.Content[i+1].Content {
			if j >= len(*m.App.Env) || item.Kind != yaml.MappingNode {
				continue
			}
			for k := 0; k+1 < len(item.Content); k += 2 {
				if item.Content[k].Value == "secret" {
					(*m.App.Env)[j].ExplicitSecret = true
				}
			}
		}
	}
}

// safeMessage returns msg unless it repeats the value it was produced from.
func safeMessage(msg, value string) string {
	if value != "" && strings.Contains(msg, value) {
		return "is invalid"
	}
	return redact.Text(msg)
}

// validate checks every present value with the rules of the REST API and refuses secrets.
func validate(m *Manifest) []Error {
	var errs []Error
	add := func(field, code, msg string) { errs = append(errs, Error{Field: field, Code: code, Message: msg}) }
	str := func(p *string) string {
		if p == nil {
			return ""
		}
		return *p
	}
	a := m.App
	in := deploy.AppInput{
		Provider:   str(a.Provider),
		BinaryPath: str(a.BinaryPath), ServiceName: str(a.ServiceName), GithubRepo: str(a.GithubRepo),
		ArtifactName: str(a.ArtifactName), RunAsUser: str(a.RunAsUser), HealthURL: str(a.HealthURL),
	}
	if a.Provider == nil {
		// The provider of an existing app is not known here: the repo path is checked against
		// it by Plan. A path that fits no provider at all is refused right away.
		in.GithubRepo = ""
		if repo := str(a.GithubRepo); repo != "" && deploy.ValidateGithubRepo(repo) != nil && deploy.ValidateGitLabProject(repo) != nil {
			add("app.githubRepo", CodeValidationFailed, "must look like owner/repo (GitHub) or group[/subgroup...]/project (GitLab)")
		}
	}
	for _, fe := range deploy.ValidateAppInput(in) {
		value := ""
		switch fe.Field {
		case "provider":
			value = str(a.Provider)
		case "binaryPath":
			value = str(a.BinaryPath)
		case "serviceName":
			value = str(a.ServiceName)
		case "githubRepo":
			value = str(a.GithubRepo)
		case "artifactName":
			value = str(a.ArtifactName)
		case "runAsUser":
			value = str(a.RunAsUser)
		case "healthUrl":
			value = str(a.HealthURL)
		}
		add("app."+fe.Field, CodeValidationFailed, safeMessage(fe.Message, value))
	}
	if a.StartupTimeoutSec != nil && (*a.StartupTimeoutSec < store.MinStartupTimeoutSec || *a.StartupTimeoutSec > store.MaxStartupTimeoutSec) {
		add("app.startupTimeoutSec", CodeValidationFailed, fmt.Sprintf("must be %d..%d seconds", store.MinStartupTimeoutSec, store.MaxStartupTimeoutSec))
	}
	if a.SoakSec != nil && (*a.SoakSec < 0 || *a.SoakSec > store.MaxSoakSec) {
		add("app.soakSec", CodeValidationFailed, fmt.Sprintf("must be 0..%d seconds", store.MaxSoakSec))
	}
	if a.Args != nil {
		for i, arg := range *a.Args {
			field := "app.args[" + strconv.Itoa(i) + "]"
			if err := store.ValidateServiceArg(arg); err != nil {
				add(field, CodeValidationFailed, "contains a control character or is too long")
				continue
			}
			if looksLikeCredential(arg) {
				add(field, CodeSecretInManifest, "looks like a credential; a manifest never carries a secret (set it with a proposal)")
			}
		}
	}
	if a.Env != nil {
		seen := map[string]bool{}
		for i, e := range *a.Env {
			field := "app.env[" + strconv.Itoa(i) + "]"
			if err := store.ValidateEnvVarName(e.Name); err != nil {
				add(field+".name", CodeValidationFailed, "the variable name is empty or has characters outside [A-Za-z0-9_]")
				continue
			}
			if seen[e.Name] {
				add(field+".name", CodeDuplicateEnv, "the variable is listed twice")
				continue
			}
			seen[e.Name] = true
			switch {
			case e.Secret && e.Value != nil:
				add(field, CodeSecretInManifest, "a variable marked secret must not carry a value in a manifest")
			case e.Secret:
				// named only: fine
			case e.Value == nil:
				add(field, CodeValidationFailed, "give a value, or mark the variable secret: true to only name it")
			case store.ValidateServiceArg(*e.Value) != nil:
				add(field, CodeValidationFailed, "the value contains a control character or is too long")
			case looksLikeCredential(*e.Value) || (!e.ExplicitSecret && store.DefaultEnvSecret(e.Name) && *e.Value != ""):
				add(field, CodeSecretInManifest, "the value looks like a secret; a manifest never carries one (mark it secret: true and set it with a proposal)")
			}
		}
	}
	return errs
}

// looksLikeCredential is true when the generic credential patterns of the redactor match.
func looksLikeCredential(s string) bool { return redact.Text(s) != s }
