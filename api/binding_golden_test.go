package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Bnei-Baruch/vh-srv-orders/repo"
)

// testdata/binding.golden is what gin's binding made of each request type the
// handlers bind, for bodies chosen where its rules are least obvious: empty,
// null, malformed, unknown fields, wrong types, and each binding:"required"
// field missing or zero — gin's validator counts 0, false and the zero time as
// missing. The error text is recorded verbatim because handlers send it back
// in their 400 body. A replacement binder is held to this file.

type bindingTarget struct {
	name string
	mode string // json: ShouldBindJSON; bind: Bind, which picks by Content-Type and answers 400 itself
	new  func() any
}

// codeBody is the anonymous body type of handleRedeemCoupon, repeated here
// because an anonymous type cannot be named. Keep the two in step.
type codeBody struct {
	Code string `json:"code" binding:"required"`
}

func bindingTargets() []bindingTarget {
	return []bindingTarget{
		{"repo.ManualDiscountReq", "json", func() any { return new(repo.ManualDiscountReq) }},
		{"repo.RequestOrder", "json", func() any { return new(repo.RequestOrder) }},
		{"repo.RequestToken", "json", func() any { return new(repo.RequestToken) }},
		{"repo.RequestUpdateToken", "json", func() any { return new(repo.RequestUpdateToken) }},
		{"repo.RequestPaid", "json", func() any { return new(repo.RequestPaid) }},
		{"repo.SpecialKeycloakIdUpdate", "json", func() any { return new(repo.SpecialKeycloakIdUpdate) }},
		{"repo.Special", "json", func() any { return new(repo.Special) }},
		{"api.req (orders flag)", "json", func() any { return new(flagRequest) }},
		{"repo.Account", "json", func() any { return new(repo.Account) }},
		{"repo.AccountMergeRequest", "json", func() any { return new(repo.AccountMergeRequest) }},
		{"api.checkoutNotification", "json", func() any { return new(checkoutNotification) }},
		{"api.couponCreateReq", "json", func() any { return new(couponCreateReq) }},
		{"api.couponUpdateReq", "json", func() any { return new(couponUpdateReq) }},
		{"api.codeBody (redeem)", "json", func() any { return new(codeBody) }},
		{"repo.HHRequestReq", "json", func() any { return new(repo.HHRequestReq) }},
		{"repo.HHRequestConclusion", "json", func() any { return new(repo.HHRequestConclusion) }},
		{"repo.Order", "json", func() any { return new(repo.Order) }},
		{"repo.OfflinePaymentRequest", "json", func() any { return new(repo.OfflinePaymentRequest) }},
		{"repo.CardDetails", "json", func() any { return new(repo.CardDetails) }},
		{"repo.OperationReq", "bind", func() any { return new(repo.OperationReq) }},
	}
}

// flagRequest is handleOrdersFlag's local request type, repeated for the same
// reason as codeBody.
type flagRequest struct {
	Flag  string `json:"flag"`
	Month int64  `json:"month"`
	Year  int64  `json:"year"`
}

type bindingCase struct {
	target      bindingTarget
	contentType string
	body        string
}

func (bc bindingCase) String() string {
	return fmt.Sprintf("%s %s [%s] %s", bc.target.name, bc.target.mode, bc.contentType, bc.body)
}

func (bc bindingCase) request() *http.Request {
	req := httptest.NewRequest(http.MethodPost, "/x", strings.NewReader(bc.body))
	if bc.contentType != "" {
		req.Header.Set("Content-Type", bc.contentType)
	}
	return req
}

// requiredFields are the json names and types of a struct's binding:"required"
// fields.
func requiredFields(t reflect.Type) []reflect.StructField {
	var out []reflect.StructField
	for i := range t.NumField() {
		f := t.Field(i)
		if strings.Contains(f.Tag.Get("binding"), "required") {
			out = append(out, f)
		}
	}
	return out
}

func jsonName(f reflect.StructField) string {
	name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
	if name == "" {
		return f.Name
	}
	return name
}

// sampleValue is a non-zero JSON value for a field's type.
func sampleValue(t reflect.Type) any {
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t == reflect.TypeOf(time.Time{}) {
		return "2026-01-02T03:04:05Z"
	}
	switch t.Kind() {
	case reflect.String:
		return "x"
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Float32, reflect.Float64:
		return 1
	case reflect.Bool:
		return true
	}
	return map[string]any{}
}

func zeroValue(t reflect.Type) any {
	if t.Kind() == reflect.Pointer {
		return nil
	}
	if t == reflect.TypeOf(time.Time{}) {
		return "0001-01-01T00:00:00Z"
	}
	return reflect.Zero(t).Interface()
}

func marshal(m map[string]any) string {
	b, _ := json.Marshal(m)
	return string(b)
}

func bindingCases() []bindingCase {
	var cases []bindingCase
	const js = "application/json"
	for _, target := range bindingTargets() {
		typ := reflect.TypeOf(target.new()).Elem()
		required := requiredFields(typ)
		valid := map[string]any{}
		for _, f := range required {
			valid[jsonName(f)] = sampleValue(f.Type)
		}

		bodies := []string{"", "{}", "null", "[]", "{", `{"unknown_field":1}`, marshal(valid), `"a string"`}
		for _, f := range required {
			without, zero, wrong := map[string]any{}, map[string]any{}, map[string]any{}
			for k, v := range valid {
				without[k], zero[k], wrong[k] = v, v, v
			}
			delete(without, jsonName(f))
			zero[jsonName(f)] = zeroValue(f.Type)
			wrong[jsonName(f)] = []int{1}
			bodies = append(bodies, marshal(without), marshal(zero), marshal(wrong))
		}
		for _, body := range bodies {
			cases = append(cases, bindingCase{target, js, body})
		}
		if target.mode == "bind" {
			for _, c := range []struct{ ct, body string }{
				{"application/x-www-form-urlencoded", "type=email_update&new_email=a%40example.org&old_email=b%40example.org&new_keycloak_id=k"},
				{"application/x-www-form-urlencoded", "type=email_update&new_email=a%40example.org"},
				{"application/x-www-form-urlencoded", ""},
				{"application/x-www-form-urlencoded", "new_email=&old_email="},
				{"", `{"new_email":"a","old_email":"b"}`},
				{"text/plain", `{"new_email":"a","old_email":"b"}`},
				{"application/json; charset=utf-8", `{"new_email":"a","old_email":"b"}`},
			} {
				cases = append(cases, bindingCase{target, c.ct, c.body})
			}
		}
	}
	return cases
}

// bindingOutcome renders a bind: the error, what was written for a mode that
// answers by itself, and the value as JSON.
func bindingOutcome(bc bindingCase, dst any, err error, w *httptest.ResponseRecorder) string {
	var b strings.Builder
	b.WriteString(bc.String() + "\n  err: ")
	if err != nil {
		b.WriteString(strings.ReplaceAll(err.Error(), "\n", `\n`))
	} else {
		b.WriteString("<nil>")
	}
	if bc.target.mode == "bind" {
		fmt.Fprintf(&b, "\n  response: %d %q", w.Code, w.Body.String())
	}
	value, _ := json.Marshal(dst)
	fmt.Fprintf(&b, "\n  value: %s", value)
	return b.String()
}

func readBindingGolden(t *testing.T) map[string]string {
	t.Helper()
	data, err := os.ReadFile("testdata/binding.golden")
	if err != nil {
		t.Fatalf("%v — run go test ./api -run TestBindingGoldenFromGin -update to record it", err)
	}
	golden := map[string]string{}
	for _, block := range strings.Split(strings.TrimSuffix(string(data), "\n"), "\n\n") {
		header, _, _ := strings.Cut(block, "\n")
		golden[header] = block
	}
	return golden
}
