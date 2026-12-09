package redact

import (
	"encoding/base64"
	"net/url"
	"strings"
	"testing"
)

// 003 E (FR-016, FR-069, NFR-002, research R-E3, incident LV-23): the redactor replaces
// secret env values of an app (>= 6 characters; also their base64 / URL-encoded forms when
// >= 12), well-known credential patterns, and the whole value of every unit line
// `Environment=` up to the end of the line. Synthetic values only (HANDOFF §2.8).

func TestRedact_EnvValues(t *testing.T) {
	r := New(Secret{Name: "DATABASE_URL", Value: "postgres-pass-123456"}, Secret{Name: "SHORT", Value: "abc12"}, Secret{Name: "PIN", Value: "123456"})
	out := r.Redact("connecting with postgres-pass-123456 and abc12, pin 123456")
	if strings.Contains(out, "postgres-pass-123456") || !strings.Contains(out, "[redacted:DATABASE_URL]") {
		t.Errorf("secret value survived: %q", out)
	}
	if !strings.Contains(out, "abc12") {
		t.Errorf("a value shorter than 6 characters must stay (too many false hits): %q", out)
	}
	if strings.Contains(out, "123456") || !strings.Contains(out, "[redacted:PIN]") {
		t.Errorf("a 6-character value must be redacted: %q", out)
	}
}

func TestRedact_EncodedForms(t *testing.T) {
	v := "s3cr3t-value-for-test" // >= 12
	r := New(Secret{Name: "API_SECRET", Value: v})
	for _, enc := range []string{
		base64.StdEncoding.EncodeToString([]byte(v)),
		base64.URLEncoding.EncodeToString([]byte(v)),
		base64.RawStdEncoding.EncodeToString([]byte(v)),
		url.QueryEscape("a b/" + v)[len("a+b%2F"):],
		url.QueryEscape(v + "&x"),
	} {
		out := r.Redact("payload=" + enc)
		if strings.Contains(out, enc) {
			t.Errorf("encoded form %q survived: %q", enc, out)
		}
	}
	short := New(Secret{Name: "S", Value: "sixchr"})
	b := base64.StdEncoding.EncodeToString([]byte("sixchr"))
	if out := short.Redact(b); out != b {
		t.Errorf("base64 of a value under 12 characters is not searched (false hits): %q", out)
	}
}

func TestRedact_Patterns(t *testing.T) {
	cases := []struct{ in, gone string }{
		{"token ghp_" + strings.Repeat("A", 36), "ghp_" + strings.Repeat("A", 36)},
		{"github_pat_" + strings.Repeat("b", 30) + "_x", "github_pat_" + strings.Repeat("b", 30)},
		{"gho_" + strings.Repeat("C", 30), "gho_" + strings.Repeat("C", 30)},
		{"ghs_" + strings.Repeat("d", 30), "ghs_" + strings.Repeat("d", 30)},
		{"adt_" + strings.Repeat("E", 43), "adt_" + strings.Repeat("E", 43)},
		{"key AKIA" + strings.Repeat("Z", 16) + " end", "AKIA" + strings.Repeat("Z", 16)},
		{"jwt eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJ4In0.c2lnbmF0dXJl", "eyJzdWIiOiJ4In0"},
		{"Authorization: Bearer abc.def-ghi", "abc.def-ghi"},
		{"clone https://user:p4ssw0rd@example.invalid/repo.git", "p4ssw0rd"},
		{"bot 1234567:" + strings.Repeat("Q", 35), strings.Repeat("Q", 35)},
	}
	r := New()
	for _, c := range cases {
		out := r.Redact(c.in)
		if strings.Contains(out, c.gone) || !strings.Contains(out, "[redacted") {
			t.Errorf("Redact(%q) = %q, want %q gone", c.in, out, c.gone)
		}
	}
	if out := r.Redact("https://example.invalid/path?x=1"); out != "https://example.invalid/path?x=1" {
		t.Errorf("a URL without credentials must stay: %q", out)
	}
}

// LV-23: the unit renders Environment=NAME="value"; a redaction that stops at the first
// quote (the research incident) leaks the value. The whole rest of the line goes.
func TestRedact_UnitEnvironmentLineToEndOfLine(t *testing.T) {
	unit := "[Service]\n" +
		"ExecStart=/opt/app/app\n" +
		`Environment=BOT_TOKEN="123:abc def"` + "\n" +
		`Environment="APP_HASH=ab%%cd ef" "OTHER=1"` + "\n" +
		`  Environment=PLAIN=value-with-no-quotes` + "\n" +
		"User=app\n"
	out := New().Redact(unit)
	for _, gone := range []string{"123:abc def", "abc", "ab%%cd", "ef\"", "OTHER=1", "value-with-no-quotes"} {
		if strings.Contains(out, gone) {
			t.Errorf("unit value %q survived:\n%s", gone, out)
		}
	}
	for _, keep := range []string{"ExecStart=/opt/app/app", "User=app", "Environment=BOT_TOKEN=[redacted]", "Environment=APP_HASH=[redacted]", "Environment=PLAIN=[redacted]"} {
		if !strings.Contains(out, keep) {
			t.Errorf("redacted unit lost %q:\n%s", keep, out)
		}
	}
}

func TestRedact_LongestValueFirst(t *testing.T) {
	r := New(Secret{Name: "A", Value: "secret-1"}, Secret{Name: "B", Value: "secret-12345"})
	if out := r.Redact("x secret-12345 y"); out != "x [redacted:B] y" {
		t.Errorf("overlapping values: %q", out)
	}
}

// FuzzRedact_NoSecretSurvives: any value of at least 6 characters, embedded raw, quoted,
// in a unit line, base64 (>= 12) or URL-encoded (>= 12), never survives.
func FuzzRedact_NoSecretSurvives(f *testing.F) {
	for _, seed := range []string{"hunter2-pass", "123:abc", "a b c d e f", `q"uo"te$%`, "ünïcødé-secret", "%%percent%%", "line\nbreak-value"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, v string) {
		if len(v) < 6 || strings.TrimSpace(v) == "" {
			return
		}
		r := New(Secret{Name: "FUZZ_SECRET", Value: v})
		marker := "[redacted:FUZZ_SECRET] [redacted] Environment=FUZZ_SECRET= log: ="
		if strings.Contains(marker, v) {
			return // the value is part of the replacement text itself
		}
		texts := []string{"log: " + v, `Environment=FUZZ_SECRET="` + v + `"`, v + v}
		if len(v) >= 12 {
			texts = append(texts, "log: "+base64.StdEncoding.EncodeToString([]byte(v)), "log: "+url.QueryEscape(v))
		}
		for _, text := range texts {
			out := r.Redact(text)
			if strings.Contains(out, v) {
				t.Fatalf("value %q survived in %q", v, out)
			}
			if len(v) >= 12 {
				for _, enc := range []string{base64.StdEncoding.EncodeToString([]byte(v)), url.QueryEscape(v)} {
					if enc != v && strings.Contains(text, enc) && strings.Contains(out, enc) {
						t.Fatalf("encoded %q survived in %q", enc, out)
					}
				}
			}
		}
	})
}
