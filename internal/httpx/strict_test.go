package httpx

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/cloudwego/hertz/pkg/app"
)

type strictBody struct {
	Name  string   `json:"name"`
	Count int      `json:"count"`
	Tags  []string `json:"tags"`
}

func strictCtx(body string) *app.RequestContext {
	c := app.NewContext(0)
	c.Request.SetBody([]byte(body))
	c.Request.Header.SetContentTypeBytes([]byte("application/json"))
	return c
}

func TestDecodeStrict_AcceptsKnownFields(t *testing.T) {
	var v strictBody
	if err := DecodeStrict(strictCtx(`{"name":"a","count":2,"tags":["x"]}`), &v); err != nil {
		t.Fatalf("DecodeStrict: %v", err)
	}
	if v.Name != "a" || v.Count != 2 || len(v.Tags) != 1 {
		t.Fatalf("decoded %+v", v)
	}
}

func TestDecodeStrict_RejectsUnknownField(t *testing.T) {
	var v strictBody
	err := DecodeStrict(strictCtx(`{"name":"a","confirm":true}`), &v)
	var se *StrictDecodeError
	if !errors.As(err, &se) || se.Code != CodeValidationFailed || se.Field != "confirm" {
		t.Fatalf("err = %#v, want validation_failed on field confirm", err)
	}
}

func TestDecodeStrict_RejectsTrailingData(t *testing.T) {
	for _, body := range []string{`{"name":"a"}{"name":"b"}`, `{"name":"a"} x`, `{"name":"a"}]`} {
		var v strictBody
		err := DecodeStrict(strictCtx(body), &v)
		var se *StrictDecodeError
		if !errors.As(err, &se) || se.Code != CodeValidationFailed {
			t.Fatalf("%s: err = %#v, want validation_failed", body, err)
		}
	}
	// Trailing whitespace is fine.
	var v strictBody
	if err := DecodeStrict(strictCtx("{\"name\":\"a\"}\n  \t"), &v); err != nil {
		t.Fatalf("trailing whitespace: %v", err)
	}
}

func TestDecodeStrict_TypeErrorNamesField(t *testing.T) {
	var v strictBody
	err := DecodeStrict(strictCtx(`{"count":"two"}`), &v)
	var se *StrictDecodeError
	if !errors.As(err, &se) || se.Code != CodeValidationFailed || se.Field != "count" {
		t.Fatalf("err = %#v, want validation_failed on field count", err)
	}
}

func TestDecodeStrict_MalformedJSONIsInvalidJSON(t *testing.T) {
	for _, body := range []string{``, `{"name":`, `not json`} {
		var v strictBody
		err := DecodeStrict(strictCtx(body), &v)
		var se *StrictDecodeError
		if !errors.As(err, &se) || se.Code != CodeInvalidJSON {
			t.Fatalf("%q: err = %#v, want invalid_json", body, err)
		}
	}
}

// Field names are matched exactly, unlike encoding/json's case-insensitive default
// (NC-12): "Name" is an unknown field for a strict endpoint.
func TestDecodeStrict_FieldNamesAreCaseSensitive(t *testing.T) {
	var v strictBody
	err := DecodeStrict(strictCtx(`{"Name":"a"}`), &v)
	var se *StrictDecodeError
	if !errors.As(err, &se) || se.Field != "Name" {
		t.Fatalf("err = %#v, want unknown field Name", err)
	}
}

func TestWriteDecodeError_Envelope(t *testing.T) {
	c := strictCtx(`{"x":1}`)
	var v strictBody
	err := DecodeStrict(c, &v)
	WriteDecodeError(c, err)
	if c.Response.StatusCode() != 400 {
		t.Fatalf("status = %d", c.Response.StatusCode())
	}
	var e APIError
	if err := json.Unmarshal(c.Response.Body(), &e); err != nil {
		t.Fatal(err)
	}
	if e.Code != CodeValidationFailed || len(e.Errors) != 1 || e.Errors[0].Field != "x" {
		t.Fatalf("envelope = %+v", e)
	}
}
