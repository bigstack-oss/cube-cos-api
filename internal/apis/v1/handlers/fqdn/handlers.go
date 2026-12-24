package fqdn

import (
	"net/http"

	"github.com/bigstack-oss/cube-cos-api/internal/apis"
)

// Serving the web UIs on an FQDN (cubesys.fqdn).
//
// The first four are called by the CLI on a control node (cluster> fqdn) with the node token,
// and by the COS UI for a cluster admin (#2571). The control it reaches applies the change on
// itself, then on every other node one at a time through the /fqdn/node endpoints, then runs
// the cluster-wide part once: Keycloak's hostname, the SAML clients, Rancher, the ceph
// dashboard. Each node keeps the FQDN as a hex_config tuning, so it is applied again when the
// node bootstraps.
//
// Changing the FQDN or installing a private key is for cluster admins and nodes only, so the
// router refuses anyone else on the first four. The /fqdn/node endpoints are for nodes only: a
// control calls them on its peers, never a user.
var Handlers = []apis.Handler{
	{
		Version: apis.V1,
		Method:  http.MethodGet,
		Path:    "/fqdn",
		Func:    getFqdn,
		Access:  apis.AccessAdmin,
	},
	{
		Version: apis.V1,
		Method:  http.MethodPut,
		Path:    "/fqdn",
		Func:    setFqdn,
		Access:  apis.AccessAdmin,
	},
	{
		Version: apis.V1,
		Method:  http.MethodDelete,
		Path:    "/fqdn",
		Func:    resetFqdn,
		Access:  apis.AccessAdmin,
	},
	{
		Version: apis.V1,
		Method:  http.MethodPut,
		Path:    "/fqdn/certificate",
		Func:    installCertificate,
		Access:  apis.AccessAdmin,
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
