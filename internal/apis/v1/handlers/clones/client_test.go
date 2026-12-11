package clones

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gophercloud/gophercloud/v2"
	"github.com/gophercloud/gophercloud/v2/openstack/blockstorage/v3/volumes"
	"github.com/gophercloud/gophercloud/v2/openstack/identity/v3/tokens"
	"github.com/stretchr/testify/require"
)

func catalogEntry(kind, url string) map[string]any {
	return map[string]any{
		"type":      kind,
		"name":      kind,
		"endpoints": []map[string]any{{"interface": "public", "region": "RegionOne", "url": url}},
	}
}

// serveFakeKeystone answers the token lookup with a catalog whose
// block-storage endpoints carry the token's project, as CubeCOS registers
// them (http://<vip>:8776/v3/%(project_id)s).
func serveFakeKeystone(t *testing.T, project string, seenTokens *[]string) *httptest.Server {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*seenTokens = append(*seenTokens, r.Header.Get("X-Auth-Token"))
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/identity/v3/auth/tokens":
			json.NewEncoder(w).Encode(map[string]any{"token": map[string]any{
				"project": map[string]any{"id": project, "name": "alpha", "domain": map[string]any{"id": "default", "name": "Default"}},
				"catalog": []map[string]any{
					catalogEntry("volumev2", srv.URL+"/volume/v2/"+project),
					catalogEntry("volumev3", srv.URL+"/volume/v3/"+project),
					catalogEntry("compute", srv.URL+"/compute/v2.1"),
					catalogEntry("image", srv.URL+"/image/v2"),
					catalogEntry("network", srv.URL+"/network/v2.0"),
				},
			}})
		case "/volume/v3/" + project + "/volumes/vol-1":
			json.NewEncoder(w).Encode(map[string]any{"volume": map[string]any{"id": "vol-1", "status": "available"}})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	identity := &gophercloud.ServiceClient{
		ProviderClient: &gophercloud.ProviderClient{},
		Endpoint:       srv.URL + "/identity/v3/",
	}
	identity.ProviderClient.SetToken("api-admin-tok")

	original := lookupToken
	lookupToken = func(ctx context.Context, token string) tokens.GetResult {
		return tokens.Get(ctx, identity, token)
	}
	t.Cleanup(func() { lookupToken = original })

	return srv
}

func TestUserClientsUseTheTokensOwnProjectEndpoint(t *testing.T) {
	t.Setenv("OS_REGION_NAME", "RegionOne")
	seen := []string{}
	srv := serveFakeKeystone(t, "p-alpha", &seen)

	clients, err := newUserClients(context.Background(), "alice-tok")
	require.NoError(t, err)
	require.Equal(t, srv.URL+"/volume/v3/p-alpha/", clients.storage.Endpoint)
	require.Equal(t, srv.URL+"/compute/v2.1/", clients.compute.Endpoint)

	volume, err := volumes.Get(context.Background(), clients.storage, "vol-1").Extract()
	require.NoError(t, err)
	require.Equal(t, "vol-1", volume.ID)
	require.Equal(t, "alice-tok", seen[len(seen)-1])
}

func TestUserClientsRefuseAnUnknownToken(t *testing.T) {
	seen := []string{}
	serveFakeKeystone(t, "p-alpha", &seen)
	lookupToken = func(ctx context.Context, token string) tokens.GetResult {
		r := tokens.GetResult{}
		r.Err = gophercloud.ErrUnexpectedResponseCode{Actual: http.StatusNotFound}
		return r
	}

	_, err := newUserClients(context.Background(), "gone-tok")
	require.Error(t, err)

	_, err = newUserClients(context.Background(), "")
	require.Error(t, err)
}
