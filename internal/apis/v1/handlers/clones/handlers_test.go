package clones

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bigstack-oss/cube-cos-api/internal/auths/authz"
	"github.com/bigstack-oss/cube-cos-api/internal/definition/v1/auths"
	"github.com/bigstack-oss/cube-cos-api/internal/definition/v1/clones"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

var (
	alice = authz.Caller{User: "alice", ProjectId: "p-alpha", ProjectName: "alpha", Roles: []string{"member"}}
	bob   = authz.Caller{User: "bob", ProjectId: "p-beta", ProjectName: "beta", Roles: []string{"member"}}
	admin = authz.Caller{User: "admin", ProjectId: "p-admin", ProjectName: "admin", IsAdmin: true}
)

type handlerEnv struct {
	cloud   *fakeCloud
	store   *memoryStore
	started []*flow
	tokens  []string
}

// setupHandlers routes requests the way the API does, with the caller and
// the auth type the request carries standing in for authentication.
func setupHandlers(t *testing.T, caller authz.Caller, authType string, callerErr error) (*gin.Engine, *handlerEnv) {
	env := &handlerEnv{cloud: newFakeCloud(), store: newMemoryStore()}

	originalResolve, originalCloud, originalStore, originalStart := resolveCaller, newCloud, taskStore, startFlow
	t.Cleanup(func() {
		resolveCaller, newCloud, taskStore, startFlow = originalResolve, originalCloud, originalStore, originalStart
	})

	resolveCaller = func(c *gin.Context) (authz.Caller, error) { return caller, callerErr }
	newCloud = func(token string) (cloud, error) {
		env.tokens = append(env.tokens, token)
		return env.cloud, nil
	}
	taskStore = func() store { return env.store }
	startFlow = func(f *flow) { env.started = append(env.started, f) }

	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set("authType", authType)
		c.Next()
	})
	for _, h := range Handlers {
		router.Handle(h.Method, "/api/v1/datacenters/:DataCenter"+h.Path, h.Func)
	}

	return router, env
}

func post(router *gin.Engine, serverId, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/v1/datacenters/cc1/servers/"+serverId+"/clones", strings.NewReader(body))
	req.Header.Set("X-Auth-Token", "alice-tok")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

func get(router *gin.Engine, id string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/api/v1/datacenters/cc1/servers/clones/"+id, nil)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

const validBody = `{"name":" web-clone ","networks":["n-1","n-2"]}`

func TestCloneIsAcceptedWithTheTaskId(t *testing.T) {
	router, env := setupHandlers(t, alice, auths.Openstack, nil)
	rec := post(router, "src", validBody)

	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	resp := struct {
		Data struct {
			Id string `json:"id"`
		} `json:"data"`
	}{}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.NotEmpty(t, resp.Data.Id)

	require.Equal(t, []string{"alice-tok"}, env.tokens)
	require.Len(t, env.started, 1)
	task, err := env.store.get(resp.Data.Id)
	require.NoError(t, err)
	require.Equal(t, "web-clone", task.Name)
	require.Equal(t, []string{"n-1", "n-2"}, task.Networks)
	require.Equal(t, "p-alpha", task.ProjectId)
	require.Equal(t, clones.Processing, task.State)
	require.Equal(t, clones.Accepted, task.Step)
}

func TestCloneOfShutoffServerIsAccepted(t *testing.T) {
	router, env := setupHandlers(t, alice, auths.Openstack, nil)
	env.cloud.source.status = "SHUTOFF"

	require.Equal(t, http.StatusAccepted, post(router, "src", validBody).Code)
}

func TestCloneRefusesAServerThatIsNotActiveOrShutoff(t *testing.T) {
	router, env := setupHandlers(t, alice, auths.Openstack, nil)
	env.cloud.source.status = "BUILD"

	rec := post(router, "src", validBody)
	require.Equal(t, http.StatusConflict, rec.Code)
	require.Contains(t, rec.Body.String(), "is BUILD")
	require.Empty(t, env.started)
}

func TestCloneRefusesAServerOfAnotherProject(t *testing.T) {
	// An admin token sees servers of every project; the clone would land in
	// the caller's project, not the server's.
	router, env := setupHandlers(t, admin, auths.Openstack, nil)

	require.Equal(t, http.StatusForbidden, post(router, "src", validBody).Code)
	require.Empty(t, env.started)
}

func TestCloneOfAMissingServerIsNotFound(t *testing.T) {
	router, env := setupHandlers(t, alice, auths.Openstack, nil)
	env.cloud.fail["getServer"] = errNotFound

	require.Equal(t, http.StatusNotFound, post(router, "src", validBody).Code)
}

func TestCloneRefusesABadRequest(t *testing.T) {
	router, env := setupHandlers(t, alice, auths.Openstack, nil)
	for _, body := range []string{
		`{"name":"web-clone","networks":[]}`,
		`{"name":"web-clone"}`,
		`{"name":"  ","networks":["n-1"]}`,
		`{"name":"web-clone","networks":["n-1",""]}`,
		`not json`,
	} {
		require.Equal(t, http.StatusBadRequest, post(router, "src", body).Code, body)
	}
	require.Empty(t, env.started)
}

func TestCloneNeedsAnOpenstackToken(t *testing.T) {
	router, env := setupHandlers(t, authz.Caller{User: "kc-admin", IsAdmin: true}, auths.Oidc, nil)

	require.Equal(t, http.StatusForbidden, post(router, "src", validBody).Code)
	require.Empty(t, env.tokens)
}

func TestCloneAnswersUnavailableWhenTheCallerCannotBeLookedUp(t *testing.T) {
	router, _ := setupHandlers(t, authz.Caller{}, auths.Openstack, authz.ErrUnavailable)

	require.Equal(t, http.StatusServiceUnavailable, post(router, "src", validBody).Code)
}

func TestCloneRefusesAnUnresolvedCaller(t *testing.T) {
	router, _ := setupHandlers(t, authz.Caller{}, auths.Openstack, errors.New("cannot resolve the openstack token"))

	require.Equal(t, http.StatusForbidden, post(router, "src", validBody).Code)
}

func saveTask(t *testing.T, env *handlerEnv, project string) {
	require.NoError(t, env.store.save(&clones.Task{
		Id: "task-1", ProjectId: project, Name: "web-clone",
		State: clones.Failed, Step: clones.Snapshotting, Error: "Quota exceeded for resources: snapshots",
	}))
}

func TestGetCloneOfOwnProject(t *testing.T) {
	router, env := setupHandlers(t, alice, auths.Openstack, nil)
	saveTask(t, env, "p-alpha")

	rec := get(router, "task-1")
	require.Equal(t, http.StatusOK, rec.Code)
	resp := struct {
		Data map[string]any `json:"data"`
	}{}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.Equal(t, "failed", resp.Data["state"])
	require.Equal(t, "snapshotting", resp.Data["step"])
	require.Equal(t, "Quota exceeded for resources: snapshots", resp.Data["error"])
	require.NotContains(t, resp.Data, "projectId")
}

func TestGetCloneOfAnotherProjectIsNotFound(t *testing.T) {
	router, env := setupHandlers(t, bob, auths.Openstack, nil)
	saveTask(t, env, "p-alpha")

	require.Equal(t, http.StatusNotFound, get(router, "task-1").Code)
}

func TestGetCloneOfAnotherProjectForAdmin(t *testing.T) {
	router, env := setupHandlers(t, admin, auths.Openstack, nil)
	saveTask(t, env, "p-alpha")

	require.Equal(t, http.StatusOK, get(router, "task-1").Code)
}

func TestGetMissingCloneIsNotFound(t *testing.T) {
	router, _ := setupHandlers(t, alice, auths.Openstack, nil)

	require.Equal(t, http.StatusNotFound, get(router, "nope").Code)
}
