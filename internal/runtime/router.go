package runtime

import (
	"fmt"
	"strings"
	"time"

	"github.com/bigstack-oss/bigstack-dependency-go/pkg/openstack/v2"
	"github.com/bigstack-oss/cube-cos-api/internal/apis"
	"github.com/bigstack-oss/cube-cos-api/internal/apis/v1/bodies"
	clonesapi "github.com/bigstack-oss/cube-cos-api/internal/apis/v1/handlers/clones"
	datacenterapi "github.com/bigstack-oss/cube-cos-api/internal/apis/v1/handlers/datacenters"
	"github.com/bigstack-oss/cube-cos-api/internal/apis/v1/handlers/events"
	firmwaresapi "github.com/bigstack-oss/cube-cos-api/internal/apis/v1/handlers/firmwares"
	fixpacksapi "github.com/bigstack-oss/cube-cos-api/internal/apis/v1/handlers/fixpacks"
	fqdnapi "github.com/bigstack-oss/cube-cos-api/internal/apis/v1/handlers/fqdn"
	grafanapi "github.com/bigstack-oss/cube-cos-api/internal/apis/v1/handlers/grafana"
	"github.com/bigstack-oss/cube-cos-api/internal/apis/v1/handlers/healths"
	imagesapi "github.com/bigstack-oss/cube-cos-api/internal/apis/v1/handlers/images"
	"github.com/bigstack-oss/cube-cos-api/internal/apis/v1/handlers/integrations"
	licenseapi "github.com/bigstack-oss/cube-cos-api/internal/apis/v1/handlers/licenses"
	"github.com/bigstack-oss/cube-cos-api/internal/apis/v1/handlers/logout"
	meapi "github.com/bigstack-oss/cube-cos-api/internal/apis/v1/handlers/me"
	"github.com/bigstack-oss/cube-cos-api/internal/apis/v1/handlers/metrics"
	nodeapi "github.com/bigstack-oss/cube-cos-api/internal/apis/v1/handlers/nodes"
	notificationsapi "github.com/bigstack-oss/cube-cos-api/internal/apis/v1/handlers/notifications"
	opensearchapi "github.com/bigstack-oss/cube-cos-api/internal/apis/v1/handlers/opensearch"
	servicesapi "github.com/bigstack-oss/cube-cos-api/internal/apis/v1/handlers/services"
	settingsapi "github.com/bigstack-oss/cube-cos-api/internal/apis/v1/handlers/settings"
	"github.com/bigstack-oss/cube-cos-api/internal/apis/v1/handlers/supportfiles"
	"github.com/bigstack-oss/cube-cos-api/internal/apis/v1/handlers/tokens"
	triggerapi "github.com/bigstack-oss/cube-cos-api/internal/apis/v1/handlers/triggers"
	tuningapi "github.com/bigstack-oss/cube-cos-api/internal/apis/v1/handlers/tunings"
	volumesapi "github.com/bigstack-oss/cube-cos-api/internal/apis/v1/handlers/volumes"
	"github.com/bigstack-oss/cube-cos-api/internal/apis/v1/queries"
	"github.com/bigstack-oss/cube-cos-api/internal/auths/oidc"
	"github.com/bigstack-oss/cube-cos-api/internal/auths/saml"
	"github.com/bigstack-oss/cube-cos-api/internal/definition/v1/auths"
	"github.com/bigstack-oss/cube-cos-api/internal/definition/v1/base"
	"github.com/bigstack-oss/cube-cos-api/internal/definition/v1/clones"
	"github.com/bigstack-oss/cube-cos-api/internal/definition/v1/firmwares"
	"github.com/bigstack-oss/cube-cos-api/internal/definition/v1/fixpacks"
	"github.com/bigstack-oss/cube-cos-api/internal/definition/v1/fqdn"
	"github.com/bigstack-oss/cube-cos-api/internal/definition/v1/grafana"
	"github.com/bigstack-oss/cube-cos-api/internal/definition/v1/health"
	"github.com/bigstack-oss/cube-cos-api/internal/definition/v1/images"
	"github.com/bigstack-oss/cube-cos-api/internal/definition/v1/integration"
	"github.com/bigstack-oss/cube-cos-api/internal/definition/v1/licenses"
	"github.com/bigstack-oss/cube-cos-api/internal/definition/v1/me"
	"github.com/bigstack-oss/cube-cos-api/internal/definition/v1/metric"
	"github.com/bigstack-oss/cube-cos-api/internal/definition/v1/nodes"
	"github.com/bigstack-oss/cube-cos-api/internal/definition/v1/notifications"
	"github.com/bigstack-oss/cube-cos-api/internal/definition/v1/opensearch"
	"github.com/bigstack-oss/cube-cos-api/internal/definition/v1/services"
	"github.com/bigstack-oss/cube-cos-api/internal/definition/v1/settings"
	"github.com/bigstack-oss/cube-cos-api/internal/definition/v1/support"
	"github.com/bigstack-oss/cube-cos-api/internal/definition/v1/triggers"
	"github.com/bigstack-oss/cube-cos-api/internal/definition/v1/tunings"
	"github.com/bigstack-oss/cube-cos-api/internal/definition/v1/volumes"
	"github.com/bigstack-oss/cube-cos-api/internal/operators/v1/ingest"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/micro/plugins/v5/server/http"
	log "go-micro.dev/v5/logger"
	"go-micro.dev/v5/server"
)

func newHttpServer() (*server.Server, error) {
	router := newGinRouter()
	prepareApiHandlersByRole()
	err := registerHandlersByCurrentRole(router)
	if err != nil {
		log.Errorf("runtime: failed to register handlers(%v)", err)
		return nil, err
	}

	srv := http.NewServer(
		server.Name(base.ServiceDiscoveryIdentity),
		server.Metadata(base.NodeMetadata),
		server.WithLogger(log.DefaultLogger),
		server.Address(base.ListenAddr),
		server.Advertise(base.AdvertiseAddr),
	)

	return &srv,
		srv.Handle(srv.NewHandler(router))
}

func newGinRouter() *gin.Engine {
	gin.SetMode(gin.ReleaseMode)
	router := gin.New()
	router.Use(gin.Recovery())
	router.Use(traceTime)
	router.Use(filterReq)
	router.Use(initReqId)
	router.Any("/live", checkLive())
	router.Any("/saml/*any", saml.ServeSaml())
	router.Use(verifyAuthToken())
	router.Use(conditionalSaml())
	return router
}

func setRoleHandlersToRouter(router *gin.Engine, handlers []apis.Handler) {
	for _, h := range handlers {
		if h.Version == "" {
			log.Warnf("runtime: skip invalid API registration: %s %s(no version provided)", h.Method, h.Path)
			continue
		}

		urlParentPath := getUrlParentPath(h)
		versionGroup := router.Group(urlParentPath)
		versionGroup.Handle(h.Method, h.Path, authorize(h), h.Func)
		log.Infof(
			"register API: %s %s",
			h.Method,
			fmt.Sprintf("%s%s", urlParentPath, h.Path),
		)
	}
}

func getUrlParentPath(h apis.Handler) string {
	if h.IsNotUnderDataCenter {
		return h.Version
	}

	return fmt.Sprintf("%s/datacenters/:DataCenter", h.Version)
}

func prepareApiHandlersByRole() {
	apis.RegisterHandlersToRoles(
		base.DataCenters,
		datacenterapi.Handlers,
		nodes.RoleControl,
		nodes.RoleModerator,
		nodes.RoleEdgeCore,
	)

	apis.RegisterHandlersToRoles(
		services.ModuleName,
		servicesapi.Handlers,
		nodes.RoleControl,
		nodes.RoleModerator,
		nodes.RoleEdgeCore,
	)

	apis.RegisterHandlersToRoles(
		me.Module,
		meapi.Handlers,
		nodes.RoleControl,
		nodes.RoleModerator,
		nodes.RoleEdgeCore,
	)

	apis.RegisterHandlersToRoles(
		integration.Module,
		integrations.Handlers,
		nodes.RoleControl,
		nodes.RoleCompute,
		nodes.RoleModerator,
		nodes.RoleEdgeCore,
	)

	apis.RegisterHandlersToRoles(
		health.Module,
		healths.Handlers,
		nodes.RoleControl,
		nodes.RoleCompute,
		nodes.RoleStorage,
		nodes.RoleModerator,
		nodes.RoleEdgeCore,
	)

	apis.RegisterHandlersToRoles(
		events.Module,
		events.Handlers,
		nodes.RoleControl,
		nodes.RoleModerator,
		nodes.RoleEdgeCore,
	)

	apis.RegisterHandlersToRoles(
		nodes.Module,
		nodeapi.Handlers,
		nodes.RoleControl,
		nodes.RoleCompute,
		nodes.RoleStorage,
		nodes.RoleModerator,
		nodes.RoleEdgeCore,
	)

	apis.RegisterHandlersToRoles(
		tunings.Module,
		tuningapi.Handlers,
		nodes.RoleControl,
		nodes.RoleCompute,
		nodes.RoleStorage,
		nodes.RoleModerator,
		nodes.RoleEdgeCore,
	)

	apis.RegisterHandlersToRoles(
		metric.Module,
		metrics.Handlers,
		nodes.RoleControl,
		nodes.RoleCompute,
		nodes.RoleStorage,
		nodes.RoleModerator,
		nodes.RoleEdgeCore,
	)

	apis.RegisterHandlersToRoles(
		auths.Tokens,
		tokens.Handlers,
		nodes.RoleControl,
		nodes.RoleModerator,
		nodes.RoleEdgeCore,
	)

	apis.RegisterHandlersToRoles(
		auths.Logout,
		logout.Handlers,
		nodes.RoleControl,
		nodes.RoleModerator,
		nodes.RoleEdgeCore,
	)

	apis.RegisterHandlersToRoles(
		licenses.Module,
		licenseapi.Handlers,
		nodes.RoleControl,
		nodes.RoleModerator,
		nodes.RoleEdgeCore,
	)

	apis.RegisterHandlersToRoles(
		triggers.Module,
		triggerapi.Handlers,
		nodes.RoleControl,
		nodes.RoleModerator,
		nodes.RoleEdgeCore,
	)

	apis.RegisterHandlersToRoles(
		support.Files,
		supportfiles.Handlers,
		nodes.RoleControl,
		nodes.RoleCompute,
		nodes.RoleStorage,
		nodes.RoleEdgeCore,
		nodes.RoleModerator,
	)

	apis.RegisterHandlersToRoles(
		grafana.Module,
		grafanapi.Handlers,
		nodes.RoleControl,
		nodes.RoleModerator,
		nodes.RoleEdgeCore,
	)

	apis.RegisterHandlersToRoles(
		opensearch.Module,
		opensearchapi.Handlers,
		nodes.RoleControl,
		nodes.RoleModerator,
		nodes.RoleEdgeCore,
	)

	apis.RegisterHandlersToRoles(
		settings.Module,
		settingsapi.Handlers,
		nodes.RoleControl,
		nodes.RoleModerator,
		nodes.RoleEdgeCore,
	)

	apis.RegisterHandlersToRoles(
		notifications.Module,
		notificationsapi.Handlers,
		nodes.RoleControl,
		nodes.RoleModerator,
		nodes.RoleEdgeCore,
	)

	apis.RegisterHandlersToRoles(
		images.Module,
		imagesapi.Handlers,
		nodes.RoleControl,
		nodes.RoleModerator,
		nodes.RoleEdgeCore,
	)

	apis.RegisterHandlersToRoles(
		volumes.Module,
		volumesapi.Handlers,
		nodes.RoleControl,
		nodes.RoleModerator,
		nodes.RoleEdgeCore,
	)

	apis.RegisterHandlersToRoles(
		clones.Module,
		clonesapi.Handlers,
		nodes.RoleControl,
		nodes.RoleModerator,
		nodes.RoleEdgeCore,
	)

	apis.RegisterHandlersToRoles(
		firmwares.Module,
		firmwaresapi.Handlers,
		nodes.RoleControl,
		nodes.RoleCompute,
		nodes.RoleStorage,
		nodes.RoleModerator,
		nodes.RoleEdgeCore,
	)

	apis.RegisterHandlersToRoles(
		fixpacks.Module,
		fixpacksapi.Handlers,
		nodes.RoleControl,
		nodes.RoleCompute,
		nodes.RoleStorage,
		nodes.RoleModerator,
		nodes.RoleEdgeCore,
	)

	// every role: each node takes the FQDN through /fqdn/node; changing it is refused on
	// anything but a control
	apis.RegisterHandlersToRoles(
		fqdn.Module,
		fqdnapi.Handlers,
		nodes.RoleControl,
		nodes.RoleCompute,
		nodes.RoleStorage,
		nodes.RoleModerator,
		nodes.RoleEdgeCore,
	)
}

func traceTime(c *gin.Context) {
	start := time.Now()
	c.Next()
	elapsed := time.Since(start)

	reqId := queries.GetReqId(c)
	if isLiveCheck(c) {
		logLiveCheck(c, reqId, elapsed)
		return
	}

	// Successful, fast requests (e.g. dashboard polling /notifications, /events)
	// log at Debug to avoid flooding; errors and slow requests stay at Info.
	if c.Writer.Status() < 400 && elapsed < time.Second {
		log.Debugf(
			"req(%s): %s (%s)",
			reqId,
			genReqMsg(c),
			elapsed,
		)
		return
	}

	log.Infof(
		"req(%s): %s (%s)",
		reqId,
		genReqMsg(c),
		elapsed,
	)
}

func initReqId(c *gin.Context) {
	reqId := uuid.New().String()[:8]
	c.Set("reqId", reqId)
	c.Next()
}

func checkLive() gin.HandlerFunc {
	return func(c *gin.Context) {
		bodies.SetOk(c, "api is alive", nil)
	}
}

// Tests replace these to run the middleware chain without a SAML SP or Keycloak.
var (
	samlAuthRequest = saml.AuthRequest
	verifyOidcToken = func(token string) (string, error) {
		claims, err := oidc.VerifyToken(token)
		if err != nil {
			return "", err
		}

		return claims.PreferredUsername, nil
	}
)

func verifyAuthToken() gin.HandlerFunc {
	return func(c *gin.Context) {
		if isAuthFreeReq(c) {
			c.Set("isTokenValid", true)
			c.Set("authType", auths.None)
			c.Set("authUser", c.ClientIP())
			c.Next()
			return
		}

		if caller, ok := parseIngestCaller(c); ok {
			c.Set("isTokenValid", true)
			c.Set("isIngest", true)
			c.Set("authType", auths.Ingest)
			c.Set("authUser", caller)
			c.Next()
			return
		}

		internalToken := parseInternalToken(c)
		if isValidInternalToken(c, internalToken) {
			c.Set("isTokenValid", true)
			c.Set("isNode", true)
			c.Set("authType", auths.Oidc)
			c.Set("authUser", c.ClientIP())
			c.Next()
			return
		}

		if isValidOpenstackToken(c) {
			c.Set("isTokenValid", true)
			c.Set("authType", auths.Openstack)
			c.Set("authUser", c.ClientIP())
			c.Next()
			return
		}

		oidcToken := parseOidcToken(c)
		username, err := verifyOidcToken(oidcToken)
		if err == nil {
			c.Set("isTokenValid", true)
			c.Set("authType", auths.Oidc)
			c.Set("authUser", username)
		}

		c.Next()
	}
}

func parseInternalToken(c *gin.Context) string {
	node := c.GetHeader("Node")
	if node == "" {
		return ""
	}

	auth := c.GetHeader("Authorization")
	if auth == "" {
		return ""
	}

	const bearer = "Bearer "
	if !strings.HasPrefix(auth, bearer) {
		return ""
	}

	return strings.TrimPrefix(auth, bearer)
}

// parseIngestCaller names the event ingest caller whose Basic credentials the request carries.
func parseIngestCaller(c *gin.Context) (string, bool) {
	name, password, ok := c.Request.BasicAuth()
	if !ok {
		return "", false
	}

	return ingest.Authenticate(name, password)
}

func parseOidcToken(c *gin.Context) string {
	auth := c.GetHeader("Authorization")
	if auth == "" {
		return ""
	}

	const bearer = "Bearer "
	if !strings.HasPrefix(auth, bearer) {
		return ""
	}

	return strings.TrimPrefix(auth, bearer)
}

func isValidInternalToken(c *gin.Context, token string) bool {
	node := c.GetHeader("Node")
	return token == nodes.GenToken(node)
}

func isValidOpenstackToken(c *gin.Context) bool {
	token := c.GetHeader("X-Auth-Token")
	if token == "" {
		return false
	}

	h := openstack.GetGlobalHelper()
	err := h.ValidToken(token)
	return err == nil
}

func conditionalSaml() gin.HandlerFunc {
	return func(c *gin.Context) {
		_, found := c.Get("isTokenValid")
		if found {
			c.Next()
			return
		}

		if isTokenRequest(c) {
			c.Next()
			return
		}

		c.Set("authType", auths.Saml)
		samlAuthRequest(c)
	}
}

func isTokenRequest(c *gin.Context) bool {
	return c.Request.Method == "POST" &&
		c.FullPath() == dcRoute("/tokens")
}

func registerHandlersByCurrentRole(router *gin.Engine) error {
	roleHandlers := apis.GetRoleHandlers(base.CurrentRole)
	if len(roleHandlers) == 0 {
		return fmt.Errorf("no handlers found for role(%s)", base.CurrentRole)
	}

	for _, handlers := range roleHandlers {
		setRoleHandlersToRouter(router, handlers)
	}

	return nil
}
