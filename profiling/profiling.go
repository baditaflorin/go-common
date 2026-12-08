// Package profiling provides opt-in continuous Go profiling through Grafana
// Pyroscope. Importing this package has no runtime effect until a server
// address is configured.
//
// Environment (all optional except the server address):
//
//	PYROSCOPE_SERVER_ADDRESS  the receiver; unset keeps profiling off
//	PYROSCOPE_UPLOAD_RATE     push interval, 10s to 1m
//	APP_ENVIRONMENT           tag environment
//	APP_VERSION               tag version (else the version passed to WithVersion)
//	FLEET_NODE                tag host: the logical server this replica runs on
//	PROFILING_INSTANCE        tag instance: a stable name for one container
//
// Per server or all servers of one service in Pyroscope:
//
//	one server   {service_name="ad-density",host="infer-runtime"}
//	all servers  {service_name="ad-density"}
//	one server, every service  {host="dockerhost"}
package profiling

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/baditaflorin/go-common/secrets"
	pyroscope "github.com/grafana/pyroscope-go"
)

const (
	serverAddressEnv  = "PYROSCOPE_SERVER_ADDRESS"
	uploadRateEnv     = "PYROSCOPE_UPLOAD_RATE"
	environmentEnv    = "APP_ENVIRONMENT"
	versionEnv        = "APP_VERSION"
	nodeEnv           = "FLEET_NODE"
	instanceEnv       = "PROFILING_INSTANCE"
	userFileEnv       = "PYROSCOPE_BASIC_AUTH_USER_FILE"
	passwordFileEnv   = "PYROSCOPE_BASIC_AUTH_PASSWORD_FILE"
	userSecretEnv     = "PYROSCOPE_BASIC_AUTH_USER_SECRET"
	passwordSecretEnv = "PYROSCOPE_BASIC_AUTH_PASSWORD_SECRET"
	maxSecretBytes    = 8 << 10
	defaultUpload     = 15 * time.Second
)

// StopFunc stops the profiler and flushes its last profile batch. It is safe
// to call more than once.
type StopFunc func()

var processProfiler struct {
	sync.Mutex
	serviceName string
	stop        StopFunc
}

var startProfiler = func(config pyroscope.Config) (StopFunc, error) {
	profiler, err := pyroscope.Start(config)
	if err != nil {
		return nil, err
	}
	return func() { _ = profiler.Stop() }, nil
}

// Option adjusts StartFromEnvWithOptions. The environment always wins over an
// Option, so an operator can still override what the caller passes.
type Option func(*options)

type options struct {
	version string
}

// WithVersion supplies the service's own version, used for the "version" tag
// when APP_VERSION is not set. A service already knows its version (the
// /version endpoint answers it), so it need not also export APP_VERSION for
// profiles to be comparable before and after a deploy.
func WithVersion(version string) Option {
	return func(o *options) { o.version = strings.TrimSpace(version) }
}

// StartFromEnv starts profiling for serviceName when
// PYROSCOPE_SERVER_ADDRESS is configured. The endpoint is required to use
// HTTPS, except for localhost development. Remote endpoints require separate
// file-mounted basic-auth credentials. An unset endpoint is a no-op, which
// keeps the same binary safe to deploy before profiling is enabled centrally.
//
// Every profile is pushed with the tags environment, version, host and
// instance, each only when it is known (see deploymentTags), so that one
// service running on several servers can be viewed per server or as the sum of
// them. host is the FLEET_NODE the fleet gives each replica.
func StartFromEnv(serviceName string) (StopFunc, error) {
	return StartFromEnvWithOptions(serviceName)
}

// StartFromEnvWithOptions is StartFromEnv with options, for a caller that knows
// more than the environment does (WithVersion). The environment always wins over
// an Option.
func StartFromEnvWithOptions(serviceName string, opts ...Option) (StopFunc, error) {
	address := strings.TrimSpace(os.Getenv(serverAddressEnv))
	if address == "" {
		return func() {}, nil
	}

	processProfiler.Lock()
	defer processProfiler.Unlock()
	if processProfiler.stop != nil {
		if processProfiler.serviceName != serviceName {
			return nil, fmt.Errorf("profiling: already started for service %q", processProfiler.serviceName)
		}
		return processProfiler.stop, nil
	}

	user, password, err := loadBasicAuth(os.Getenv, func(name string) (string, error) {
		client, err := secrets.NewFromEnv(os.Getenv, nil)
		if err != nil {
			return "", err
		}
		return client.Get(context.Background(), name)
	})
	if err != nil {
		return nil, err
	}

	var o options
	for _, opt := range opts {
		opt(&o)
	}
	config, err := makeConfig(
		serviceName,
		address,
		deploymentTags(os.Getenv, o),
		user,
		password,
		strings.TrimSpace(os.Getenv(uploadRateEnv)),
	)
	if err != nil {
		return nil, err
	}

	stopProfiler, err := startProfiler(config)
	if err != nil {
		return nil, fmt.Errorf("profiling: start Pyroscope client: %w", err)
	}
	var stopOnce sync.Once
	stop := func() { stopOnce.Do(stopProfiler) }
	processProfiler.serviceName = serviceName
	processProfiler.stop = stop
	return stop, nil
}

// loadBasicAuth resolves either protected file mounts or service-scoped
// Fleet Secrets names. Secret lookup is lazy: services without the profiling
// endpoint configured do not need vault access.
func loadBasicAuth(getenv func(string) string, getSecret func(string) (string, error)) (string, string, error) {
	userSecret := strings.TrimSpace(getenv(userSecretEnv))
	passwordSecret := strings.TrimSpace(getenv(passwordSecretEnv))
	userFile := strings.TrimSpace(getenv(userFileEnv))
	passwordFile := strings.TrimSpace(getenv(passwordFileEnv))
	if (userSecret == "") != (passwordSecret == "") || (userFile == "") != (passwordFile == "") {
		return "", "", fmt.Errorf("profiling: basic-auth user and password must both be configured")
	}
	if (userSecret != "" || passwordSecret != "") && (userFile != "" || passwordFile != "") {
		return "", "", fmt.Errorf("profiling: configure basic-auth credentials using either secret names or files")
	}
	if userSecret == "" && passwordSecret == "" && userFile == "" && passwordFile == "" {
		return "", "", nil
	}
	if userSecret != "" {
		if getSecret == nil {
			return "", "", fmt.Errorf("profiling: Fleet Secrets reader is unavailable")
		}
		user, err := getSecret(userSecret)
		if err != nil {
			return "", "", fmt.Errorf("profiling: could not load basic-auth user from Fleet Secrets")
		}
		password, err := getSecret(passwordSecret)
		if err != nil {
			return "", "", fmt.Errorf("profiling: could not load basic-auth password from Fleet Secrets")
		}
		return strings.TrimSpace(user), strings.TrimSpace(password), nil
	}
	user, err := readSecretFilePath(userFile)
	if err != nil {
		return "", "", fmt.Errorf("profiling: could not load basic-auth user file")
	}
	password, err := readSecretFilePath(passwordFile)
	if err != nil {
		return "", "", fmt.Errorf("profiling: could not load basic-auth password file")
	}
	return user, password, nil
}

func makeConfig(serviceName, address string, tags map[string]string, user, password, uploadRate string) (pyroscope.Config, error) {
	if serviceName == "" || !validLabel(serviceName) {
		return pyroscope.Config{}, fmt.Errorf("profiling: service name must be a non-empty stable identifier")
	}
	parsed, err := url.Parse(address)
	if err != nil || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return pyroscope.Config{}, fmt.Errorf("profiling: server address must be an absolute URL without credentials, query, or fragment")
	}
	local := isLoopback(parsed.Hostname())
	if parsed.Scheme != "https" && !(local && parsed.Scheme == "http") {
		return pyroscope.Config{}, fmt.Errorf("profiling: remote server address must use HTTPS")
	}
	if !local && (user == "" || password == "") {
		return pyroscope.Config{}, fmt.Errorf("profiling: remote server requires file-mounted basic-auth credentials")
	}
	if (user == "") != (password == "") {
		return pyroscope.Config{}, fmt.Errorf("profiling: basic-auth user and password must both be configured")
	}

	rate := defaultUpload
	if uploadRate != "" {
		rate, err = time.ParseDuration(uploadRate)
		if err != nil || rate < 10*time.Second || rate > time.Minute {
			return pyroscope.Config{}, fmt.Errorf("profiling: upload rate must be between 10s and 1m")
		}
	}

	if len(tags) == 0 {
		tags = nil
	}
	return pyroscope.Config{
		ApplicationName:   serviceName,
		ServerAddress:     address,
		BasicAuthUser:     user,
		BasicAuthPassword: password,
		UploadRate:        rate,
		DisableGCRuns:     true,
		ProfileTypes: []pyroscope.ProfileType{
			pyroscope.ProfileCPU,
			pyroscope.ProfileAllocSpace,
			pyroscope.ProfileInuseSpace,
			pyroscope.ProfileGoroutines,
		},
		Tags: tags,
	}, nil
}

// deploymentTags returns the labels that tell one running copy of a service
// from another. Each is added only when its value is known and valid, so a
// service that does not set one is profiled exactly as before:
//
//   - environment: APP_ENVIRONMENT.
//   - version: APP_VERSION, else the version the caller passed with WithVersion.
//   - host: FLEET_NODE, the logical host (VM) a replica runs on, as the fleet
//     renders it into the container. It is the same value the Fleet Graph writer
//     sends as X-Fleet-Node, so a profile and a graph event of one replica agree.
//     Only a lower-case DNS label is accepted; anything else is ignored rather
//     than failing the profiler.
//   - instance: PROFILING_INSTANCE, a stable name for one container when a
//     service runs two copies on one host. It is never taken from the container
//     id or hostname, which change on every redeploy and would make a new series
//     each time.
func deploymentTags(getenv func(string) string, o options) map[string]string {
	tags := make(map[string]string, 4)
	if v := strings.TrimSpace(getenv(environmentEnv)); v != "" && validLabel(v) {
		tags["environment"] = v
	}
	version := strings.TrimSpace(getenv(versionEnv))
	if version == "" {
		version = o.version
	}
	if version != "" && validLabel(version) {
		tags["version"] = version
	}
	if node := strings.ToLower(strings.TrimSpace(getenv(nodeEnv))); validNodeLabel(node) {
		tags["host"] = node
	}
	if v := strings.TrimSpace(getenv(instanceEnv)); v != "" && validLabel(v) {
		tags["instance"] = v
	}
	return tags
}

func readSecretFile(envName string) (string, error) {
	path := strings.TrimSpace(os.Getenv(envName))
	if path == "" {
		return "", nil
	}
	return readSecretFilePath(path)
}

func readSecretFilePath(path string) (string, error) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("profiling: secret file is unavailable or has unsafe permissions")
	}
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("profiling: secret file could not be opened")
	}
	defer f.Close()
	value, err := io.ReadAll(io.LimitReader(f, maxSecretBytes+1))
	if err != nil {
		return "", fmt.Errorf("profiling: secret file could not be read")
	}
	if len(value) > maxSecretBytes {
		return "", fmt.Errorf("profiling: secret file exceeds the %d-byte limit", maxSecretBytes)
	}
	return strings.TrimSpace(string(value)), nil
}

func isLoopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// validNodeLabel reports whether value is a lower-case DNS label of at most 63
// characters, the form FLEET_NODE has everywhere else in the fleet (the graph
// package applies the same rule to the X-Fleet-Node header).
func validNodeLabel(value string) bool {
	if len(value) == 0 || len(value) > 63 || value[0] == '-' || value[len(value)-1] == '-' {
		return false
	}
	for _, r := range value {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-') {
			return false
		}
	}
	return true
}

func validLabel(value string) bool {
	if len(value) == 0 || len(value) > 128 {
		return false
	}
	for _, r := range value {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("._-", r)) {
			return false
		}
	}
	return true
}
