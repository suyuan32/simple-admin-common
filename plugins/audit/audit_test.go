package audit

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/zeromicro/go-zero/core/logx"
	"github.com/zeromicro/go-zero/rest/pathvar"
)

func TestAccessAndOutcome(t *testing.T) {
	var out bytes.Buffer
	old := logx.Reset()
	defer logx.SetWriter(old)
	logx.SetWriter(logx.NewWriter(&out))
	ctx := context.WithValue(t.Context(), "delegatedBy", "operator")
	ctx = context.WithValue(ctx, "userId", "effective")
	r := httptest.NewRequestWithContext(ctx, "POST", "/item/secret-id?q=secret-query", strings.NewReader("secret-body"))
	r.Header.Set("Authorization", "secret-token")
	r = pathvar.WithVars(r, map[string]string{"id": "secret-id"})
	w := httptest.NewRecorder()
	Access(func(w http.ResponseWriter, r *http.Request) {
		Record(r.Context(), "bad.input", map[string]string{"password": "secret"}, nil)
		var err error
		defer Track(r.Context(), "role.update", 123, &err)
		err = errors.New("secret-message")
		w.WriteHeader(202)
		w.Write([]byte("secret-response"))
	})(w, r)
	for _, part := range []string{"role.update", "error", "operator", "effective", "api_access", "202", "/item/:id", "123"} {
		if !strings.Contains(out.String(), part) {
			t.Fatalf("missing %s: %s", part, out.String())
		}
	}
	if strings.Contains(out.String(), "secret") || w.Code != 202 || w.Body.String() != "secret-response" {
		t.Fatal(out.String())
	}
}
