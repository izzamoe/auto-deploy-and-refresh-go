package httpx

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"

	"github.com/cloudwego/hertz/pkg/app"
)

// StrictDecodeError is a request body that a strict (003) endpoint refuses. Code is
// CodeInvalidJSON for a body that is not JSON at all and CodeValidationFailed for a
// well-formed body that does not match the schema (unknown field, wrong type, data
// after the value). Field names the offending field when there is one.
type StrictDecodeError struct {
	Code    string
	Field   string
	Message string // safe, fixed text (no input echoed except the field name)
}

func (e *StrictDecodeError) Error() string {
	if e.Field != "" {
		return fmt.Sprintf("%s: %s (%s)", e.Code, e.Message, e.Field)
	}
	return e.Code + ": " + e.Message
}

// DecodeStrict decodes the request body into v for an endpoint added by 003 (research
// R-B4, FR-029c): unknown fields are rejected, field names must match exactly (no
// case-insensitive match, NC-12) and nothing but whitespace may follow the value. The
// v1 endpoints keep their tolerant BindJSON (Q6).
func DecodeStrict(c *app.RequestContext, v any) error {
	body := c.Request.Body()
	if len(bytes.TrimSpace(body)) == 0 {
		return &StrictDecodeError{Code: CodeInvalidJSON, Message: "Request body must be a JSON object"}
	}
	// encoding/json matches keys case-insensitively, so first reject keys that are not
	// exact struct field names (the json decoder below then catches the rest).
	if f, ok := unknownTopLevelKey(body, v); ok {
		return &StrictDecodeError{Code: CodeValidationFailed, Field: f, Message: "unknown field"}
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return classifyDecodeError(err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return &StrictDecodeError{Code: CodeValidationFailed, Message: "unexpected data after the JSON value"}
	}
	return nil
}

// WriteDecodeError writes the 400 envelope for an error returned by DecodeStrict.
func WriteDecodeError(c *app.RequestContext, err error) {
	var se *StrictDecodeError
	if !errors.As(err, &se) {
		WriteError(c, 400, CodeInvalidJSON, "Invalid JSON body")
		return
	}
	if se.Code == CodeInvalidJSON {
		WriteError(c, 400, CodeInvalidJSON, "Invalid JSON body")
		return
	}
	WriteError(c, 400, CodeValidationFailed, "Request body does not match the schema",
		FieldError{Field: se.Field, Code: "invalid", Message: se.Message})
}

func classifyDecodeError(err error) error {
	var syn *json.SyntaxError
	var typ *json.UnmarshalTypeError
	switch {
	case errors.As(err, &typ):
		return &StrictDecodeError{Code: CodeValidationFailed, Field: typ.Field, Message: "wrong type"}
	case errors.As(err, &syn), errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, io.EOF):
		return &StrictDecodeError{Code: CodeInvalidJSON, Message: "Invalid JSON body"}
	}
	msg := err.Error()
	if f, ok := strings.CutPrefix(msg, "json: unknown field "); ok {
		return &StrictDecodeError{Code: CodeValidationFailed, Field: strings.Trim(f, `"`), Message: "unknown field"}
	}
	return &StrictDecodeError{Code: CodeValidationFailed, Message: "Request body does not match the schema"}
}

// unknownTopLevelKey returns a top-level key of a JSON object body that is not the
// exact json name of a field of the struct v points to. Nested objects are checked
// by the decoder's DisallowUnknownFields (case-insensitively).
func unknownTopLevelKey(body []byte, v any) (string, bool) {
	rt := reflect.TypeOf(v)
	for rt != nil && rt.Kind() == reflect.Pointer {
		rt = rt.Elem()
	}
	if rt == nil || rt.Kind() != reflect.Struct {
		return "", false
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(body, &obj) != nil {
		return "", false // not an object: the decoder reports it
	}
	names := jsonFieldNames(rt)
	for k := range obj {
		if !names[k] {
			return k, true
		}
	}
	return "", false
}

func jsonFieldNames(rt reflect.Type) map[string]bool {
	names := map[string]bool{}
	for i := 0; i < rt.NumField(); i++ {
		f := rt.Field(i)
		if !f.IsExported() {
			continue
		}
		tag := f.Tag.Get("json")
		name, _, _ := strings.Cut(tag, ",")
		if name == "-" {
			continue
		}
		if f.Anonymous && name == "" && f.Type.Kind() == reflect.Struct {
			for n := range jsonFieldNames(f.Type) {
				names[n] = true
			}
			continue
		}
		if name == "" {
			name = f.Name
		}
		names[name] = true
	}
	return names
}
