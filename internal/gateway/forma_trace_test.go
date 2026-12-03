package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/yetone/magpie/internal/provider"
)

func TestFormaAuditIDIsRecordedWithoutBecomingSession(t *testing.T) {
	fresh(t)
	const uuid = "c86b9f4f-08bd-40f4-9391-eb50627abcde"
	const id = "c86b9f4f08bd40f49391eb50627abcde"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("X-Forma-Request-Id"); got != "" {
			t.Errorf("gateway-only ID reached the provider: %q", got)
		}
		servedBy(provider.Chat, "sol")(w, r)
	}))
	t.Cleanup(upstream.Close)
	if err := provider.Save(provider.Provider{ID: "fake", Name: "Fake", Key: "test", Chat: upstream.URL + "/v1", Models: []string{"sol"}}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		header []string
		want   string
	}{
		{"valid", []string{id}, id},
		{"uuid", []string{uuid}, uuid},
		{"invalid", []string{"prompt text"}, ""},
		{"duplicate", []string{id, id}, ""},
		{"absent", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := New()
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
				strings.NewReader(`{"model":"fake/sol","messages":[{"role":"user","content":"hi"}]}`))
			for _, value := range tc.header {
				req.Header.Add("X-Forma-Request-Id", value)
			}
			req.Header.Set("X-Session-Id", "original-session")
			res := httptest.NewRecorder()
			server.Handler().ServeHTTP(res, req)
			routes := server.Trace(t.Context(), 0, 0).Routes
			if res.Code != http.StatusOK || len(routes) != 1 {
				t.Fatalf("HTTP %d, routes %d", res.Code, len(routes))
			}
			b, err := json.Marshal(routes[0])
			if err != nil {
				t.Fatal(err)
			}
			var route struct {
				FormaRequestID string `json:"formaRequestId"`
				Session        string `json:"session"`
			}
			if err := json.Unmarshal(b, &route); err != nil {
				t.Fatal(err)
			}
			if route.FormaRequestID != tc.want || route.Session != "original-session" {
				t.Fatalf("request ID %q (want %q), session %q", route.FormaRequestID, tc.want, route.Session)
			}
		})
	}
}
