package ingest

import (
	"crypto/subtle"

	"github.com/bigstack-oss/cube-cos-api/internal/config"
)

// Authenticate names the ingest caller these Basic credentials belong to. Each caller -- hex_sdk,
// Logstash, Alertmanager -- has its own name and password in cube-cos-api.yaml, which cubecos
// derives from the cluster seed on every node, so the check needs neither Keycloak nor a token.
func Authenticate(name, password string) (string, bool) {
	for _, c := range config.Opts.Spec.Ingest.Callers {
		if c.Name == "" || c.Password == "" {
			continue
		}

		nameMatches := subtle.ConstantTimeCompare([]byte(name), []byte(c.Name)) == 1
		passwordMatches := subtle.ConstantTimeCompare([]byte(password), []byte(c.Password)) == 1
		if nameMatches && passwordMatches {
			return c.Name, true
		}
	}

	return "", false
}

func callerNamed(name string) (config.IngestCaller, bool) {
	for _, c := range config.Opts.Spec.Ingest.Callers {
		if c.Name == name {
			return c, true
		}
	}

	return config.IngestCaller{}, false
}
