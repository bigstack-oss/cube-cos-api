package clones

import (
	"context"
	"errors"
	"os"

	"github.com/bigstack-oss/bigstack-dependency-go/pkg/openstack/v2"
	"github.com/gophercloud/gophercloud/v2"
	gopherstack "github.com/gophercloud/gophercloud/v2/openstack"
	"github.com/gophercloud/gophercloud/v2/openstack/identity/v3/tokens"
)

// userClients act with the caller's own Keystone token, so OpenStack checks
// the caller's rights and charges the caller's project quota.
type userClients struct {
	compute *gophercloud.ServiceClient
	storage *gophercloud.ServiceClient
	image   *gophercloud.ServiceClient
	network *gophercloud.ServiceClient
}

// lookupToken is a variable so tests can stand in for Keystone.
var lookupToken = func(ctx context.Context, token string) tokens.GetResult {
	return tokens.Get(ctx, openstack.GetGlobalHelper().Identity, token)
}

// newUserClients takes the endpoints from the token's own catalog: the
// block-storage endpoint carries the project id, so the endpoints the API's
// admin sign-in resolved point at the admin project.
func newUserClients(ctx context.Context, token string) (*userClients, error) {
	if token == "" {
		return nil, errors.New("no openstack token")
	}

	catalog, err := lookupToken(ctx, token).ExtractServiceCatalog()
	if err != nil {
		return nil, err
	}

	provider := &gophercloud.ProviderClient{}
	provider.SetToken(token)
	provider.EndpointLocator = func(opts gophercloud.EndpointOpts) (string, error) {
		return gopherstack.V3Endpoint(ctx, provider, catalog, opts)
	}

	opts := gophercloud.EndpointOpts{Region: os.Getenv("OS_REGION_NAME")}
	clients := &userClients{}
	clients.compute, err = gopherstack.NewComputeV2(provider, opts)
	if err != nil {
		return nil, err
	}

	clients.storage, err = gopherstack.NewBlockStorageV3(provider, opts)
	if err != nil {
		return nil, err
	}

	clients.image, err = gopherstack.NewImageV2(provider, opts)
	if err != nil {
		return nil, err
	}

	clients.network, err = gopherstack.NewNetworkV2(provider, opts)
	if err != nil {
		return nil, err
	}

	return clients, nil
}
