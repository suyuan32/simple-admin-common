package audit

import (
	"bufio"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/zeromicro/go-zero/core/logx"
	"github.com/zeromicro/go-zero/rest/pathvar"
)

type response struct {
	http.ResponseWriter
	status int
}

func (w *response) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *response) Flush() {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	_ = http.NewResponseController(w.ResponseWriter).Flush()
}
func (w *response) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return http.NewResponseController(w.ResponseWriter).Hijack()
}
func (w *response) WriteHeader(code int) {
	if w.status == 0 && (code >= 200 || code == 101) {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}
func (w *response) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

// Access logs transport status only, including early session/permission denials.
// Use Record for business outcomes, which may differ from the HTTP status.
func Access(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		out := &response{ResponseWriter: w}
		defer func() {
			p := recover()
			code := out.status
			if code == 0 {
				code = http.StatusOK
				if p != nil {
					code = http.StatusInternalServerError
				}
			}
			path := r.URL.Path
			for key, value := range pathvar.Vars(r) {
				if value != "" {
					path = strings.ReplaceAll(path, value, ":"+key)
				}
			}
			logger(r.Context()).Infow("access", logx.Field("event", "api_access"), logx.Field("method", r.Method), logx.Field("path", path), logx.Field("httpStatus", code), logx.Field("panic", p != nil), logx.Field("durationMs", time.Since(start).Milliseconds()))
			if p != nil {
				panic(p)
			}
		}()
		next(out, r)
	}
}
