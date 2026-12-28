package runtime

import (
	"net/http"
	"testing"

	"github.com/bigstack-oss/cube-cos-api/internal/apis"
	"github.com/bigstack-oss/cube-cos-api/internal/config"
	"github.com/stretchr/testify/require"
)

func withIngestCallers(t *testing.T) {
	t.Helper()

	original := config.Opts.Spec.Ingest
	config.Opts.Spec.Ingest = config.Ingest{Callers: []config.IngestCaller{
		{Name: "hex_sdk", Password: "hex-secret"},
		{Name: "logstash", Password: "logstash-secret", Notify: true},
	}}
	t.Cleanup(func() { config.Opts.Spec.Ingest = original })
}

func ingestHeader(name, password string) http.Header {
	req, _ := http.NewRequest(http.MethodPost, "/", nil)
	req.SetBasicAuth(name, password)
	return req.Header
}

func ingestPath() string {
	return fillRoute(dcRoute("/events"), "dc1")
}

func TestIngestCallerWritesEventsAndNothingElse(t *testing.T) {
	withIngestCallers(t)
	router := newAuthTestRouter(t)

	header := ingestHeader("hex_sdk", "hex-secret")
	var ingestRoutes []string
	for _, r := range registeredRoutes(t) {
		// served to anyone, credentials or not
		if authFreeRoutes[route{r.Method, getUrlParentPath(r.Handler) + r.Path}] {
			continue
		}

		want := http.StatusForbidden
		if r.Access == apis.AccessIngest {
			want = http.StatusOK
			ingestRoutes = append(ingestRoutes, r.Method+" "+r.path)
		}
		require.Equal(t, want, serve(router, r.Method, r.path, header), "%s %s", r.Method, r.path)
	}
	// the event write and Alertmanager's two webhooks; the handlers of
	// the webhooks refuse every caller but alertmanager themselves
	require.ElementsMatch(t, []string{
		http.MethodPost + " " + ingestPath(),
		http.MethodPost + " " + ingestPath() + "/alerts",
		http.MethodPost + " " + ingestPath() + "/alerts/exec",
	}, ingestRoutes)
}

func TestIngestRefusesAWrongPassword(t *testing.T) {
	withIngestCallers(t)
	router := newAuthTestRouter(t)

	for _, header := range []http.Header{
		ingestHeader("hex_sdk", "logstash-secret"),
		ingestHeader("logstash", ""),
		ingestHeader("admin", "hex-secret"),
		nil,
	} {
		require.Equal(t, http.StatusUnauthorized, serve(router, http.MethodPost, ingestPath(), header), header)
	}
}

func TestIngestIsNotServedThroughAProxy(t *testing.T) {
	withIngestCallers(t)
	router := newAuthTestRouter(t)

	for _, proxyHeader := range []string{"X-Forwarded-For", "Forwarded", "X-Forwarded-Proto", "X-Forwarded-Host"} {
		header := ingestHeader("logstash", "logstash-secret")
		header.Set(proxyHeader, "203.0.113.7")
		require.Equal(t, http.StatusForbidden, serve(router, http.MethodPost, ingestPath(), header), proxyHeader)
	}
}

func TestOnlyIngestCallersWriteEvents(t *testing.T) {
	withIngestCallers(t)

	router := newAuthTestRouter(t)
	require.Equal(t, http.StatusForbidden, serve(router, http.MethodPost, ingestPath(), nodeHeader()))

	router = newSamlTestRouter(t, "alice", realmAdmin(true))
	require.Equal(t, http.StatusForbidden, serve(router, http.MethodPost, ingestPath(), nil))
}
