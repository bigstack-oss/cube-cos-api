package runtime

import (
	"errors"
	"net/http"

	"github.com/bigstack-oss/cube-cos-api/internal/apis"
	"github.com/bigstack-oss/cube-cos-api/internal/apis/v1/bodies"
	"github.com/bigstack-oss/cube-cos-api/internal/apis/v1/queries"
	"github.com/bigstack-oss/cube-cos-api/internal/auths/authz"
	"github.com/bigstack-oss/cube-cos-api/internal/definition/v1/auths"
	"github.com/crewjam/saml/samlsp"
	"github.com/gin-gonic/gin"
	log "go-micro.dev/v5/logger"
)

// authorize checks that the authenticated caller may call the route, as
// declared by the route's Access.
func authorize(h apis.Handler) gin.HandlerFunc {
	return func(c *gin.Context) {
		// An ingest identity writes events and does nothing else.
		if c.GetBool("isIngest") && h.Access != apis.AccessIngest {
			refuse(c, "an event ingest caller may call the event ingest only")
			return
		}

		switch h.Access {
		case apis.AccessHandler:
			return
		case apis.AccessNode:
			if !c.GetBool("isNode") {
				refuse(c, "only cluster nodes may call this route")
			}
		case apis.AccessAdmin:
			authorizeAdmin(c)
		case apis.AccessIngest:
			authorizeIngest(c)
		default:
			if c.Request.Method != http.MethodGet {
				log.Errorf("authz(%s): %s %s declares no access", queries.GetReqId(c), c.Request.Method, c.FullPath())
				refuse(c, "this route is not open to any caller")
			}
		}
	}
}

func authorizeAdmin(c *gin.Context) {
	caller, err := authz.Resolve(c)
	if errors.Is(err, authz.ErrUnavailable) {
		bodies.SetServiceUnavailable(c, err)
		c.Abort()
		return
	}

	if err != nil || !caller.IsAdmin {
		refuse(c, "only cluster admins may call this route")
	}
}

// The headers a proxy in front of cube-cos-api adds to what it passes on.
var proxyHeaders = []string{"X-Forwarded-For", "Forwarded", "X-Forwarded-Proto", "X-Forwarded-Host"}

// authorizeIngest admits the event ingest callers, and only when they call cube-cos-api
// directly. The ingest is for the management network (#674), and both proxies that publish
// cube-cos-api further -- haproxy's public 80/443 frontends and skyline's /cos-api/ -- add
// X-Forwarded-For, which a caller cannot strip from what the proxy sends. The callers come in
// directly, or through haproxy-ha's VIP listener, which forwards TCP and adds nothing. Checking
// the header rather than the path also holds against an encoded path, which a path rule in the
// proxy would not see but the router decodes.
func authorizeIngest(c *gin.Context) {
	if !c.GetBool("isIngest") {
		refuse(c, "only event ingest callers may call this route")
		return
	}

	for _, header := range proxyHeaders {
		if len(c.Request.Header.Values(header)) > 0 {
			refuse(c, "the event ingest is not served through a proxy")
			return
		}
	}
}

func refuse(c *gin.Context, reason string) {
	log.Warnf(
		"authz(%s): refused %s %s for %s caller %s(%s)",
		queries.GetReqId(c), c.Request.Method, c.FullPath(), c.GetString("authType"), callerName(c), reason,
	)

	bodies.SetForbidden(c, errors.New(reason))
	c.Abort()
}

// callerName names the caller in the log. SAML requests carry the user in
// the session rather than in authUser.
func callerName(c *gin.Context) string {
	if c.GetString("authType") == auths.Saml {
		return samlsp.AttributeFromContext(c.Request.Context(), "username")
	}

	return c.GetString("authUser")
}
