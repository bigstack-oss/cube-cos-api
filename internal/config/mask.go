package config

import "net/url"

const masked = "******"

// Masked returns a copy of the options with every password, secret and token masked. cube-cos-api
// logs its configuration at start, and the log is no place for them. The copy shares nothing it
// masks with the options, so the running configuration keeps its values.
func (o Options) Masked() Options {
	mask(&o.Spec.Identity.Keycloak.Auth.Password)
	mask(&o.Spec.Store.MongoDB.Auth.Password)
	o.Spec.Store.MongoDB.Uri = maskUri(o.Spec.Store.MongoDB.Uri)
	mask(&o.Spec.Store.InfluxDB.Auth.Token)
	mask(&o.Spec.ResourceControl.Aws.SecretKey)
	mask(&o.Spec.ResourceControl.Openstack.Auth.Password)
	mask(&o.Spec.ResourceControl.Openstack.Auth.Token)
	mask(&o.Spec.ResourceControl.Openstack.Password)
	mask(&o.Spec.ResourceControl.Openstack.Passcode)

	callers := make([]IngestCaller, len(o.Spec.Ingest.Callers))
	for i, c := range o.Spec.Ingest.Callers {
		mask(&c.Password)
		callers[i] = c
	}
	o.Spec.Ingest.Callers = callers

	return o
}

// mask leaves an empty value empty, so the log still shows which secrets are unset.
func mask(value *string) {
	if *value != "" {
		*value = masked
	}
}

// maskUri masks the password a connection string may carry, as in mongodb://user:password@host.
// A string that does not parse is masked whole.
func maskUri(uri string) string {
	if uri == "" {
		return ""
	}

	u, err := url.Parse(uri)
	if err != nil {
		return masked
	}

	return u.Redacted()
}
