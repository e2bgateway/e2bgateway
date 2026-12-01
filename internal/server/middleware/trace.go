// Copyright The E2BGateway Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package middleware

import (
	"net/http"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

// TraceRequests creates a server span for each API request. Install it outside
// Recovery so the span observes the HTTP response after panic handling.
func TraceRequests(scrapePath string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case scrapePath, healthzPath, readyzPath, versionzPath:
				next.ServeHTTP(w, r)
				return
			}
			ctx := propagation.TraceContext{}.Extract(r.Context(), propagation.HeaderCarrier(r.Header))
			ctx, span := otel.Tracer("e2bgateway/http").Start(ctx, "HTTP request", trace.WithSpanKind(trace.SpanKindServer))
			ww := &statusWriter{ResponseWriter: w, status: http.StatusOK}
			defer func() {
				route := requestRoute(r)
				method := r.Method
				switch method {
				case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch,
					http.MethodDelete, http.MethodOptions, http.MethodTrace, http.MethodConnect:
				default:
					method = "_OTHER"
				}
				span.SetName(method + " " + route)
				span.SetAttributes(attribute.String("http.route", route), attribute.String("http.request.method", method),
					attribute.Int("http.response.status_code", ww.status))
				if ww.status >= 500 {
					span.SetStatus(codes.Error, "HTTP server error")
				}
				span.End()
			}()
			next.ServeHTTP(ww, r.WithContext(ctx))
		})
	}
}
