package fqdn

import (
	"net/http"

	"github.com/bigstack-oss/cube-cos-api/internal/apis"
)

// Serving the web UIs on an FQDN (cubesys.fqdn).
//
// The CLI on a control node (cluster> fqdn) calls the first four with the node token. The
// control it reaches applies the change on itself, then on every other node one at a time
// through the /fqdn/node endpoints, then runs the cluster-wide part once: Keycloak's hostname,
// the SAML clients, Rancher, the ceph dashboard. Each node keeps the FQDN as a hex_config
// tuning, so it is applied again when the node bootstraps.
//
// Every route is for nodes only: changing the FQDN or installing a private key is taken from
// the CLI on a node or from a peer, never from a user, so the router refuses anyone else.
var Handlers = []apis.Handler{
	{
		Version: apis.V1,
		Method:  http.MethodGet,
		Path:    "/fqdn",
		Func:    getFqdn,
		Access:  apis.AccessNode,
	},
	{
		Version: apis.V1,
		Method:  http.MethodPut,
		Path:    "/fqdn",
		Func:    setFqdn,
		Access:  apis.AccessNode,
	},
	{
		Version: apis.V1,
		Method:  http.MethodDelete,
		Path:    "/fqdn",
		Func:    resetFqdn,
		Access:  apis.AccessNode,
	},
	{
		Version: apis.V1,
		Method:  http.MethodPut,
		Path:    "/fqdn/certificate",
		Func:    installCertificate,
		Access:  apis.AccessNode,
	},
	{
		Version: apis.V1,
		Method:  http.MethodGet,
		Path:    "/fqdn/node",
		Func:    getNode,
		Access:  apis.AccessNode,
	},
	{
		Version: apis.V1,
		Method:  http.MethodPut,
		Path:    "/fqdn/node",
		Func:    setNode,
		Access:  apis.AccessNode,
	},
	{
		Version: apis.V1,
		Method:  http.MethodPut,
		Path:    "/fqdn/node/certificate",
		Func:    reloadNodeCertificate,
		Access:  apis.AccessNode,
	},
	{
		Version: apis.V1,
		Method:  http.MethodPut,
		Path:    "/fqdn/node/api",
		Func:    restartNodeApi,
		Access:  apis.AccessNode,
	},
}
