package runtime

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"time"

	"github.com/Nerzal/gocloak/v13"
	"github.com/bigstack-oss/bigstack-dependency-go/pkg/aws"
	bshttp "github.com/bigstack-oss/bigstack-dependency-go/pkg/http"
	"github.com/bigstack-oss/bigstack-dependency-go/pkg/influx"
	"github.com/bigstack-oss/bigstack-dependency-go/pkg/keycloak"
	"github.com/bigstack-oss/bigstack-dependency-go/pkg/kubernetes"
	bslog "github.com/bigstack-oss/bigstack-dependency-go/pkg/log"
	bsmongo "github.com/bigstack-oss/bigstack-dependency-go/pkg/mongo"
	"github.com/bigstack-oss/bigstack-dependency-go/pkg/openstack/v2"
	"github.com/bigstack-oss/bigstack-dependency-go/pkg/wait"
	"github.com/bigstack-oss/cube-cos-api/internal/auths/saml"
	conf "github.com/bigstack-oss/cube-cos-api/internal/config"
	"github.com/bigstack-oss/cube-cos-api/internal/definition/v1/auths"
	"github.com/bigstack-oss/cube-cos-api/internal/definition/v1/base"
	"github.com/bigstack-oss/cube-cos-api/internal/definition/v1/ceph"
	"github.com/bigstack-oss/cube-cos-api/internal/definition/v1/nodes"
	"github.com/bigstack-oss/cube-cos-api/internal/definition/v1/notifications"
	"github.com/bigstack-oss/cube-cos-api/internal/definition/v1/triggers"
	"github.com/bigstack-oss/cube-cos-api/internal/prometheus"
	"github.com/gophercloud/gophercloud/v2"
	log "go-micro.dev/v5/logger"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func initDependencies() error {
	err := newGlobalHelpers()
	if err != nil {
		return err
	}

	err = newAuthIdentities()
	if err != nil {
		return err
	}

	err = newDbHousekeeping()
	if err != nil {
		return err
	}

	err = newDryRunFacility()
	if err != nil {
		return err
	}

	return nil
}

func newGlobalHelpers() error {
	err := newGlobalLogHelper()
	if err != nil {
		log.Errorf("runtime: failed to init logger(%v)", err)
		return err
	}

	err = newGlobalHttpHelper()
	if err != nil {
		log.Errorf("runtime: failed to init http helper(%v)", err)
		return err
	}

	err = newGlobalSamlHelper()
	if err != nil {
		log.Errorf("runtime: failed to init keycloak auth(%v)", err)
		return err
	}

	err = newGlobalMongoHelper()
	if err != nil {
		log.Errorf("runtime: failed to init mongo helper(%v)", err)
		return err
	}

	err = newGlobalInfluxHelper()
	if err != nil {
		log.Errorf("runtime: failed to init influx helper(%v)", err)
		return err
	}

	prometheus.NewGlobalClient(parsePrometheusUrl())

	err = newGlobalOpenstackHelper()
	if err != nil {
		log.Errorf("runtime: failed to init openstack helper(%v)", err)
		return err
	}

	err = newGlobalKubernetesHelper()
	if err != nil {
		log.Errorf("runtime: failed to init kubernetes helper(%v)", err)
	}

	return nil
}

func newAuthIdentities() error {
	err := syncVarCubeCosApiDirs()
	if err != nil {
		log.Errorf("runtime: failed to sync cube-cos-api var dirs(%v)", err)
		return err
	}

	err = newGlobalKeycloakHelper()
	if err != nil {
		log.Errorf("runtime: failed to init keycloak helper(%v)", err)
		return err
	}

	err = newKeycloakOidcAuth()
	if err != nil {
		log.Errorf("runtime: failed to init oidc auth in keycloak(%v)", err)
		return err
	}

	err = newDefaultOidcSecret()
	if err != nil {
		log.Errorf("runtime: failed to init oidc secret in keycloak(%v)", err)
		return err
	}

	err = newServiceDiscoveryIdentity()
	if err != nil {
		log.Errorf("runtime: failed to parse service discovery identify(%v)", err)
		return err
	}

	err = newDefaultNodeToken()
	if err != nil {
		log.Errorf("runtime: failed to init node token(%v)", err)
		return err
	}

	err = newKeycloakSamlMapper()
	if err != nil {
		log.Errorf("runtime: failed to init saml mapper in keycloak(%v)", err)
		return err
	}

	err = newBucketSecret()
	if err != nil {
		log.Errorf("runtime: failed to init bucket secret(%v)", err)
		return err
	}

	err = newGlobalAwsHelper()
	if err != nil {
		log.Warnf("runtime: failed to init aws helper(%v)", err)
	}

	err = newNodeMetadata()
	if err != nil {
		log.Errorf("runtime: failed to generate node metadata(%v)", err)
		return err
	}

	return nil
}

func newDbHousekeeping() error {
	helper := bsmongo.GetGlobalHelper()
	cli, err := helper.NewCollCli(
		notifications.Db,
		notifications.ToastCollection,
	)
	if err != nil {
		log.Errorf("runtime: failed to create mongo client for ttl setup(%v)", err)
		return err
	}

	ctx, cancel := context.WithTimeout(wait.CtxSeconds(10))
	defer cancel()
	oneMonth := int32(3600 * 24 * 30)
	ttlIndex := mongo.IndexModel{
		Keys:    bson.D{{Key: "time", Value: 1}},
		Options: options.Index().SetExpireAfterSeconds(oneMonth),
	}
	_, err = cli.Indexes().CreateOne(ctx, ttlIndex)
	if err == nil {
		return nil
	}

	if ceph.IsIndexExistsError(err) {
		log.Warnf("runtime: ttl index already exists for %s(%v)", notifications.ToastCollection, err)
		return nil
	}

	return nil
}

func newDryRunFacility() error {
	err := newTriggerDryRunFacility()
	if err != nil {
		log.Errorf("runtime: failed to create dry run facility(%v)", err)
	}

	return nil
}

func newGlobalLogHelper() error {
	opts := conf.Opts.Spec.Observability.Log
	return bslog.NewGlobalHelper(
		bslog.File(opts.File),
		bslog.Level(opts.Level),
		bslog.Backups(opts.Rotation.Backups),
		bslog.Size(opts.Rotation.Size),
		bslog.TTL(opts.Rotation.TTL),
		bslog.Compress(opts.Rotation.Compress),
	)
}

func newGlobalMongoHelper() error {
	opts := parseMongoOpts()
	return bsmongo.NewGlobalHelper(
		bsmongo.Uri(opts.Uri),
		bsmongo.AuthEnable(opts.Auth.Enable),
		bsmongo.AuthSource(opts.Auth.Source),
		bsmongo.AuthUsername(opts.Auth.Username),
		bsmongo.AuthPassword(opts.Auth.Password),
		bsmongo.ReplicaSet(opts.ReplicaSet),
	)
}

func newGlobalInfluxHelper() error {
	opts := parseInfluxOpts()
	return influx.NewGlobalHelper(
		influx.Url(opts.Url),
	)
}

func newGlobalOpenstackHelper() error {
	opts := conf.Opts.Spec.Openstack
	if opts.Auth.Source == "file" {
		return openstack.NewGlobalHelperWithoutDnsService(
			openstack.AuthSource(opts.Auth.Source),
			openstack.AuthFile(opts.Auth.File),
			openstack.EnableAutoRenew(opts.Auth.EnableAutoRenew),
		)
	}

	return openstack.NewGlobalHelperWithoutDnsService(
		openstack.AuthType(opts.Auth.Type),
		openstack.AuthUrl(opts.Auth.Url),
		openstack.EnableAutoRenew(opts.Auth.EnableAutoRenew),
		openstack.ProjectName(opts.Auth.Project.Name),
		openstack.ProjectDomainName(opts.Auth.Project.Domain.Name),
		openstack.Username(opts.Auth.Username),
		openstack.Password(opts.Auth.Password),
	)
}

func newGlobalKubernetesHelper() error {
	return kubernetes.NewGlobalHelper(
		kubernetes.AuthType(kubernetes.OutOfClusterAuth),
		kubernetes.AuthFile(conf.Opts.Spec.ResourceControl.K3s.Auth),
	)
}

func newGlobalAwsHelper() error {
	opts := conf.Opts.Spec.Aws
	if opts.SecretKey == "" {
		conf.Opts.Spec.Aws.SecretKey = auths.DefaultOidcClientSecret
		opts.SecretKey = auths.DefaultOidcClientSecret
	}

	return aws.NewGlobalHelper(
		aws.Region(opts.Region),
		aws.EnableStaticCreds(opts.EnableStaticCreds),
		aws.AccessKey(opts.AccessKey),
		aws.SecretKey(opts.SecretKey),
		aws.EnableCustomURL(opts.EnableCustomURL),
		aws.S3Url(ceph.GetRadosGatewayUrl()),
		aws.InsecureSkipVerify(opts.InsecureSkipVerify),
	)
}

func newGlobalKeycloakHelper() error {
	opts := conf.Opts.Spec.Identity.Keycloak
	if opts.Ip == "" {
		opts.Ip = base.DataCenterVip
	}

	err := syncKeycloakApiServiceAccount(opts)
	if err != nil {
		log.Errorf("runtime: failed to sync keycloak api service account(%v)", err)
		return err
	}

	return keycloak.NewGlobalHelper(
		keycloak.Scheme(opts.Scheme),
		keycloak.Ip(opts.Ip),
		keycloak.Port(opts.Port),
		keycloak.Path(opts.Path),
		keycloak.Realm(opts.Realm),
		keycloak.Username(base.ServiceName),
		keycloak.Password(base.SystemSeed),
		keycloak.Insecure(opts.TlsInsecureSkipVerify),
	)
}

func syncKeycloakApiServiceAccount(opts keycloak.Options) error {
	if isApiKeycloakAccountExists(opts) {
		return nil
	}

	return initKeycloakApiServiceAccount(opts)
}

func isApiKeycloakAccountExists(opts keycloak.Options) bool {
	h, err := keycloak.NewHelper(
		keycloak.Scheme(opts.Scheme),
		keycloak.Ip(opts.Ip),
		keycloak.Port(opts.Port),
		keycloak.Path(opts.Path),
		keycloak.Realm(opts.Realm),
		keycloak.Username(base.ServiceName),
		keycloak.Password(base.SystemSeed),
		keycloak.Insecure(opts.TlsInsecureSkipVerify),
	)
	err = h.LoginAdmin()
	if err == nil {
		return true
	}

	return false
}

func initKeycloakApiServiceAccount(opts keycloak.Options) error {
	h, err := keycloak.NewHelper(
		keycloak.Scheme(opts.Scheme),
		keycloak.Ip(opts.Ip),
		keycloak.Port(opts.Port),
		keycloak.Path(opts.Path),
		keycloak.Realm(opts.Realm),
		keycloak.Username(opts.Username),
		keycloak.Password(opts.Password),
		keycloak.Insecure(opts.TlsInsecureSkipVerify),
	)
	if err != nil {
		log.Errorf("runtime: failed to new keycloak helper by admin account(%v)", err)
		return err
	}

	err = h.LoginAdmin()
	if err != nil {
		log.Errorf("runtime: failed to login keycloak admin(%v)", err)
		return err
	}

	_, err = h.CreateUser(auths.DefaultKeycloakRealm, gocloak.User{
		Username: gocloak.StringP(base.ServiceName),
		Enabled:  gocloak.BoolP(true),
	})
	if !isAcceptableCreationError(err) {
		log.Errorf("runtime: failed to create keycloak api service account(%v)", err)
		return err
	}

	user, err := h.GetUser(auths.DefaultKeycloakRealm, base.ServiceName)
	if err != nil {
		log.Errorf("runtime: failed to get keycloak api service account(%v)", err)
		return err
	}

	err = h.SetPassword(auths.DefaultKeycloakRealm, *user.ID, base.SystemSeed)
	if err != nil {
		log.Errorf("runtime: failed to set password for keycloak api service account(%v)", err)
		return err
	}

	role, err := h.GetRealmRole(auths.DefaultKeycloakRealm, "admin")
	if err != nil {
		log.Errorf("runtime: failed to get admin role(%v)", err)
		return err
	}

	err = h.AddRealmRoleToUser(auths.DefaultKeycloakRealm, *user.ID, []gocloak.Role{*role})
	if err != nil {
		log.Errorf("runtime: failed to assign admin role to keycloak api service account(%v)", err)
		return err
	}

	group, err := h.GetGroup(auths.DefaultKeycloakRealm, "cube-admins")
	if err != nil {
		log.Errorf("runtime: failed to get cube-admins group(%v)", err)
		return err
	}

	err = h.AddUserToGroup(auths.DefaultKeycloakRealm, *user.ID, *group.ID)
	if err != nil {
		log.Errorf("runtime: failed to add keycloak api service account to cube-admins group(%v)", err)
		return err
	}

	group, err = h.GetGroup(auths.DefaultKeycloakRealm, "cube-users")
	if err != nil {
		log.Errorf("runtime: failed to get cube-users group(%v)", err)
		return err
	}

	err = h.DeleteUserFromGroup(auths.DefaultKeycloakRealm, *user.ID, *group.ID)
	if err != nil {
		log.Errorf("runtime: failed to remove keycloak api service account from cube-users group(%v)", err)
		return err
	}

	return nil
}

func isAcceptableCreationError(err error) bool {
	if err == nil {
		return true
	}

	apiErr, ok := err.(*gocloak.APIError)
	if ok && apiErr.Code == http.StatusConflict {
		return true
	}

	return false
}

func newGlobalHttpHelper() error {
	return bshttp.NewGlobalHelper(
		bshttp.Timeout(180 * time.Second),
	)
}

func newGlobalSamlHelper() error {
	return saml.NewGlobalAuth(conf.Opts.Spec.Identity.Saml)
}

func newKeycloakOidcAuth() error {
	h := keycloak.GetGlobalHelper()
	err := h.LoginAdmin()
	if err != nil {
		log.Errorf("runtime: failed to login admin(%v)", err)
		return err
	}

	_, err = h.CreateClient(
		auths.DefaultKeycloakRealm,
		auths.DefaultOidcClientOpts,
	)
	if err == nil {
		return nil
	}
	if err.(*gocloak.APIError).Code == http.StatusConflict {
		return nil
	}

	return err
}

func newDefaultOidcSecret() error {
	h := keycloak.GetGlobalHelper()
	err := h.LoginAdmin()
	if err != nil {
		log.Errorf("runtime: failed to login keycloak admin(%v)", err)
		return err
	}

	clients, err := h.GetClients(
		auths.DefaultKeycloakRealm,
		gocloak.GetClientsParams{ClientID: gocloak.StringP(auths.DefaultOidcClientId)},
	)
	if err != nil {
		log.Errorf("runtime: failed to get clients(%v)", err)
		return err
	}
	if len(clients) == 0 {
		return fmt.Errorf("oidc client not found")
	}

	secret, err := h.GetClientSecret(
		auths.DefaultKeycloakRealm,
		*clients[0].ID,
	)
	if err != nil {
		log.Errorf("runtime: failed to get client secret(%v)", err)
		return err
	}

	auths.DefaultOidcClientSecret = *secret.Value
	return nil
}

func newDefaultNodeToken() error {
	auths.DefaultNodeToken = nodes.GenToken(base.Hostname)
	if auths.DefaultNodeToken == "" {
		return fmt.Errorf("failed to generate node token")
	}

	return flushDefaultNodeToken()
}

func syncVarCubeCosApiDirs() error {
	err := os.MkdirAll(base.VarRunCubeCosApiDir, 0755)
	if err != nil {
		if !os.IsExist(err) {
			log.Errorf("runtime: failed to create dir for node token(%v)", err)
			return err
		}
	}

	err = os.MkdirAll(base.VarLibCubeCosApiDir, 0755)
	if err != nil {
		if !os.IsExist(err) {
			log.Errorf("runtime: failed to create %s dir(%v)", base.VarLibCubeCosApiDir, err)
			return err
		}
	}

	return nil
}

// flushDefaultNodeToken leaves the node token where hex_sdk reads it. The token lets its holder
// call cube-cos-api as this node, and everything that reads the file runs as root, so it is
// readable by root alone.
func flushDefaultNodeToken() error {
	path := fmt.Sprintf("%s/node_token", base.VarRunCubeCosApiDir)
	err := os.WriteFile(path, []byte(auths.DefaultNodeToken), 0600)
	if err != nil {
		log.Errorf("runtime: failed to write node token to file(%v)", err)
		return err
	}

	// WriteFile keeps the mode of a file that is already there, and releases before this one
	// wrote it 0644. A restart of cube-cos-api finds that file until the node reboots.
	err = os.Chmod(path, 0600)
	if err != nil {
		log.Errorf("runtime: failed to make the node token readable by root only(%v)", err)
		return err
	}

	return nil
}

func newKeycloakSamlMapper() error {
	url := saml.GenServiceProviderMetadataUrl(conf.Opts.Spec.Identity.Saml)
	client, err := saml.GetSamlClient(url.String())
	if err != nil {
		log.Errorf("runtime: failed to get saml client(%v)", err)
		return err
	}

	return saml.CreateSamlMapper(
		*client.ID,
		genSamlMapper(),
	)
}

func newBucketSecret() error {
	h := openstack.GetGlobalHelper()
	accessKey := conf.Opts.Spec.Aws.AccessKey
	secretKey := conf.Opts.Spec.Aws.SecretKey
	if secretKey == "" {
		secretKey = auths.DefaultOidcClientSecret
	}

	userId, err := h.GetUserIdByName(accessKey)
	if err != nil {
		return err
	}

	projectId, err := h.GetProjectIdByName(auths.DefaultAdminProject)
	if err != nil {
		return err
	}

	_, err = h.CreateEc2Credential(userId, projectId, accessKey, secretKey)
	if err == nil {
		return nil
	}
	if gophercloud.ResponseCodeIs(err, http.StatusConflict) {
		return nil
	}

	return err
}

func genSamlMapper() gocloak.ProtocolMapperRepresentation {
	return gocloak.ProtocolMapperRepresentation{
		Name:           gocloak.StringP("username"),
		Protocol:       gocloak.StringP(auths.Saml),
		ProtocolMapper: gocloak.StringP("saml-user-property-mapper"),
		Config: &map[string]string{
			"user.attribute":       "username",
			"attribute.name":       "username",
			"attribute.nameformat": "Basic",
		},
	}
}

func newTriggerDryRunFacility() error {
	h := kubernetes.GetGlobalHelper()
	if h == nil {
		return nil
	}

	h.SetNamespaceClient()
	err := h.CreateNamespace(metav1.ObjectMeta{
		Name: triggers.DryRunNamespace,
	})
	if err == nil {
		return nil
	}

	if errors.IsAlreadyExists(err) {
		return nil
	}

	return fmt.Errorf(
		"failed to create trigger script dry run namespace(%v)",
		err,
	)
}
