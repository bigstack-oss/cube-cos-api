package config

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func secretOptions() Options {
	o := Options{}
	o.Spec.Identity.Keycloak.Auth.Password = "s-keycloak"
	o.Spec.Store.MongoDB.Auth.Password = "s-mongodb"
	o.Spec.Store.MongoDB.Uri = "mongodb://admin:s-mongouri@10.1.0.1:27017/?replicaSet=cube-cos-rs"
	o.Spec.Store.InfluxDB.Auth.Token = "s-influx"
	o.Spec.ResourceControl.Aws.SecretKey = "s-s3"
	o.Spec.ResourceControl.Openstack.Auth.Password = "s-osauth"
	o.Spec.ResourceControl.Openstack.Auth.Token = "s-ostoken"
	o.Spec.ResourceControl.Openstack.Password = "s-ospassword"
	o.Spec.ResourceControl.Openstack.Passcode = "s-ospasscode"
	o.Spec.Ingest.Callers = []IngestCaller{{Name: "logstash", Password: "s-ingest", Forward: true}}
	return o
}

var secrets = []string{"s-keycloak", "s-mongodb", "s-mongouri", "s-influx", "s-s3", "s-osauth", "s-ostoken", "s-ospassword", "s-ospasscode", "s-ingest"}

func TestMaskedLogHoldsNoSecret(t *testing.T) {
	masked := secretOptions().Masked()
	body, err := masked.String()
	require.NoError(t, err)

	for _, s := range secrets {
		require.NotContains(t, body, s)
	}
	require.Contains(t, body, `"name":"logstash"`)
	require.Contains(t, body, "mongodb://admin:xxxxx@10.1.0.1:27017/?replicaSet=cube-cos-rs")
}

func TestMaskingLeavesTheRunningConfigurationAlone(t *testing.T) {
	o := secretOptions()
	_ = o.Masked()

	require.Equal(t, secretOptions(), o)
}

func TestUnsetSecretsStayEmpty(t *testing.T) {
	o := Options{}
	o.Spec.Ingest.Callers = []IngestCaller{{Name: "hex_sdk"}}

	masked := o.Masked()
	require.Empty(t, masked.Spec.Store.MongoDB.Auth.Password)
	require.Empty(t, masked.Spec.Store.MongoDB.Uri)
	require.Empty(t, masked.Spec.Ingest.Callers[0].Password)
}
