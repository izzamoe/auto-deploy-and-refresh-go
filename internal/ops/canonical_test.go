package ops

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"testing"
)

// 003 F, R-F3 (FR-032): canonicalJSON and actionHash against golden vectors produced by an
// oracle that shares no code with the implementation (reference/proof/003/
// gen_canonical_vectors.py: Python's sorted, compact, non-ASCII-preserving json). A hash
// that changes between releases would orphan every pending proposal, so the vectors are
// frozen.

type canonicalVector struct {
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	Canonical string          `json:"canonical"`
	SHA256    string          `json:"sha256"`
}

func decodeUseNumber(t *testing.T, raw []byte) any {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestCanonical_GoldenVectors(t *testing.T) {
	files, err := filepath.Glob("testdata/canonical/*.json")
	if err != nil || len(files) < 8 {
		t.Fatalf("golden vectors: %v, %d files", err, len(files))
	}
	n := 0
	for _, f := range files {
		if filepath.Base(f) == "action-hash.json" {
			continue
		}
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var vec canonicalVector
		if err := json.Unmarshal(raw, &vec); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		got, err := CanonicalJSON(decodeUseNumber(t, vec.Input))
		if err != nil {
			t.Errorf("%s: %v", vec.Name, err)
			continue
		}
		if string(got) != vec.Canonical {
			t.Errorf("%s:\n got  %s\n want %s", vec.Name, got, vec.Canonical)
		}
		sum := sha256.Sum256(got)
		if hex.EncodeToString(sum[:]) != vec.SHA256 {
			t.Errorf("%s: sha256 differs", vec.Name)
		}
		n++
	}
	if n != 7 {
		t.Errorf("checked %d vectors, want 7", n)
	}
}

func TestCanonical_ActionHashGoldenVectors(t *testing.T) {
	raw, err := os.ReadFile("testdata/canonical/action-hash.json")
	if err != nil {
		t.Fatal(err)
	}
	var vecs []struct {
		Action    string          `json:"action"`
		AppID     *string         `json:"appId"`
		Params    json.RawMessage `json:"params"`
		Target    string          `json:"target"`
		Canonical string          `json:"canonical"`
		SHA256    string          `json:"sha256"`
	}
	if err := json.Unmarshal(raw, &vecs); err != nil {
		t.Fatal(err)
	}
	if len(vecs) != 4 {
		t.Fatalf("%d action hash vectors, want 4", len(vecs))
	}
	for _, v := range vecs {
		params := decodeUseNumber(t, v.Params)
		env, err := ActionEnvelope(v.Action, v.AppID, params, v.Target)
		if err != nil {
			t.Fatal(err)
		}
		if string(env) != v.Canonical {
			t.Errorf("%s envelope:\n got  %s\n want %s", v.Action, env, v.Canonical)
		}
		got, err := ActionHash(v.Action, v.AppID, params, v.Target)
		if err != nil || got != v.SHA256 {
			t.Errorf("%s: ActionHash = %q, %v, want %s", v.Action, got, err, v.SHA256)
		}
	}
}

// A different action, app, params or target changes the hash (binding of the approval).
func TestCanonical_ActionHashBindsEveryField(t *testing.T) {
	app := "a1"
	base, _ := ActionHash("env.secret_set", &app, map[string]any{"name": "K"}, "fp")
	other := "a2"
	for name, f := range map[string]func() (string, error){
		"action": func() (string, error) { return ActionHash("env.secret_unset", &app, map[string]any{"name": "K"}, "fp") },
		"app":    func() (string, error) { return ActionHash("env.secret_set", &other, map[string]any{"name": "K"}, "fp") },
		"no app": func() (string, error) { return ActionHash("env.secret_set", nil, map[string]any{"name": "K"}, "fp") },
		"params": func() (string, error) { return ActionHash("env.secret_set", &app, map[string]any{"name": "L"}, "fp") },
		"target": func() (string, error) { return ActionHash("env.secret_set", &app, map[string]any{"name": "K"}, "fp2") },
	} {
		got, err := f()
		if err != nil || got == base {
			t.Errorf("changing the %s did not change the hash (%v)", name, err)
		}
	}
	again, _ := ActionHash("env.secret_set", &app, map[string]any{"name": "K"}, "fp")
	if again != base {
		t.Errorf("the hash is not deterministic")
	}
}

func TestCanonical_GoValuesAndStructs(t *testing.T) {
	type params struct {
		Name  string `json:"name"`
		Count int    `json:"count"`
		Skip  string `json:"-"`
		Ratio float64
		Tags  []string `json:"tags"`
	}
	got, err := CanonicalJSON(params{Name: "n", Count: 3, Skip: "x", Ratio: 1.0, Tags: []string{"b", "a"}})
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"Ratio":1,"count":3,"name":"n","tags":["b","a"]}`; string(got) != want {
		t.Errorf("struct = %s, want %s", got, want)
	}
	if got, _ := CanonicalJSON(map[string]any{"a": int64(1), "b": uint8(2), "c": float32(0.5), "d": 1e21, "e": 100.0}); string(got) != `{"a":1,"b":2,"c":0.5,"d":1e+21,"e":100}` {
		t.Errorf("go numbers = %s", got)
	}
	if got, _ := CanonicalJSON(nil); string(got) != "null" {
		t.Errorf("nil = %s", got)
	}
}

func TestCanonical_RejectsWhatItCannotRepresent(t *testing.T) {
	for name, v := range map[string]any{
		"NaN":              math.NaN(),
		"Inf":              math.Inf(1),
		"invalid utf-8":    "bad\xffbyte",
		"invalid utf8 key": map[string]any{"k\xff": 1},
		"channel":          make(chan int),
	} {
		if _, err := CanonicalJSON(v); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}
