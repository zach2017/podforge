// Package provisioner implements the sidecar that turns dashboard requests
// into Kubernetes objects: dev workspaces (StatefulSets with a persistent
// home), extra volumes, Istio routing for every pod, and the SSH trust
// material mounted into each workspace.
package provisioner

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
)

// Duration is a time.Duration that reads "8h" style strings from JSON.
type Duration time.Duration

func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return errors.New(`durations must be strings such as "8h" or "30m"`)
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return err
	}
	*d = Duration(v)
	return nil
}

func (d Duration) MarshalJSON() ([]byte, error) { return json.Marshal(time.Duration(d).String()) }

// D returns the value as a time.Duration.
func (d Duration) D() time.Duration { return time.Duration(d) }

// Config is the provisioner's configuration file. The Helm chart renders it
// from values.yaml; unknown keys are rejected so that chart and binary cannot
// silently drift apart.
type Config struct {
	ListenAddr     string   `json:"listenAddr"`
	SignerSocket   string   `json:"signerSocket"`
	Namespace      string   `json:"namespace"`  // where workspaces live
	BaseDomain     string   `json:"baseDomain"` // dashboard host; pods get <pod>.<baseDomain>
	ResyncInterval Duration `json:"resyncInterval"`

	// External describes how users reach the ingress gateway from outside the
	// cluster. It is only used to print URLs and ssh commands.
	External struct {
		Host      string `json:"host"`
		HTTPSPort int    `json:"httpsPort"`
		SSHPort   int    `json:"sshPort"`
	} `json:"external"`

	Gateway struct {
		Enabled           bool              `json:"enabled"`
		HTTPGateway       string            `json:"httpGateway"`       // namespace/name of the shared HTTPS Gateway
		Selector          map[string]string `json:"selector"`          // labels of the ingress gateway pods
		SSHPort           int               `json:"sshPort"`           // gateway port that terminates TLS for SSH
		TLSCredentialName string            `json:"tlsCredentialName"` // TLS secret next to the gateway pods
		MinTLSVersion     string            `json:"minTLSVersion"`
	} `json:"gateway"`

	Workspaces struct {
		DefaultImage     string            `json:"defaultImage"`
		AllowedImages    []string          `json:"allowedImages"`
		ImagePullPolicy  string            `json:"imagePullPolicy"`
		ImagePullSecrets []string          `json:"imagePullSecrets"`
		MaxWorkspaces    int               `json:"maxWorkspaces"`
		MaxReplicas      int               `json:"maxReplicas"`
		StorageClassName string            `json:"storageClassName"`
		SSHPort          int               `json:"sshPort"`  // container port of sshd
		HTTPPort         int               `json:"httpPort"` // container port routed to https://<pod>.<baseDomain>
		User             string            `json:"user"`
		UID              int64             `json:"uid"`
		GID              int64             `json:"gid"`
		WelcomeServer    bool              `json:"welcomeServer"`
		NodeSelector     map[string]string `json:"nodeSelector"`
		Defaults         struct {
			Replicas int    `json:"replicas"`
			CPU      string `json:"cpu"`
			Memory   string `json:"memory"`
			HomeSize string `json:"homeSize"`
		} `json:"defaults"`
		Limits struct {
			MaxCPU        string `json:"maxCPU"`
			MaxMemory     string `json:"maxMemory"`
			MaxVolumeSize string `json:"maxVolumeSize"`
		} `json:"limits"`
	} `json:"workspaces"`

	SSH struct {
		DefaultUserCertTTL  Duration `json:"defaultUserCertTTL"`
		MaxUserCertTTL      Duration `json:"maxUserCertTTL"`
		HostCertTTL         Duration `json:"hostCertTTL"`
		HostCertRenewBefore Duration `json:"hostCertRenewBefore"`
		CertRetention       Duration `json:"certRetention"` // how long expired/revoked records are kept
	} `json:"ssh"`

	Auth struct {
		AdminTokenFile string   `json:"adminTokenFile"`
		SessionKeyFile string   `json:"sessionKeyFile"`
		SessionTTL     Duration `json:"sessionTTL"`
		CookieSecure   bool     `json:"cookieSecure"`
	} `json:"auth"`
}

// LoadConfig reads, defaults and validates the configuration file.
func LoadConfig(path string) (*Config, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	cfg := &Config{}
	cfg.Gateway.Enabled = true
	cfg.Auth.CookieSecure = true
	cfg.Workspaces.WelcomeServer = true
	dec := json.NewDecoder(f)
	dec.DisallowUnknownFields()
	if err := dec.Decode(cfg); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	cfg.applyDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return cfg, nil
}

func def[T comparable](v *T, d T) {
	var zero T
	if *v == zero {
		*v = d
	}
}

func (c *Config) applyDefaults() {
	def(&c.ListenAddr, "127.0.0.1:8081")
	def(&c.SignerSocket, "/run/podforge-signer/signer.sock")
	def(&c.ResyncInterval, Duration(time.Minute))
	def(&c.External.Host, "127.0.0.1")
	def(&c.External.HTTPSPort, 443)
	def(&c.External.SSHPort, 2222)
	def(&c.Gateway.SSHPort, 2222)
	def(&c.Gateway.MinTLSVersion, "TLSV1_2")
	if len(c.Gateway.Selector) == 0 {
		c.Gateway.Selector = map[string]string{"istio": "ingressgateway"}
	}
	w := &c.Workspaces
	def(&w.ImagePullPolicy, "IfNotPresent")
	def(&w.MaxWorkspaces, 20)
	def(&w.MaxReplicas, 5)
	def(&w.SSHPort, 2222)
	def(&w.HTTPPort, 8080)
	def(&w.User, "dev")
	def(&w.UID, 1000)
	def(&w.GID, 1000)
	def(&w.Defaults.Replicas, 1)
	def(&w.Defaults.CPU, "500m")
	def(&w.Defaults.Memory, "512Mi")
	def(&w.Defaults.HomeSize, "2Gi")
	def(&w.Limits.MaxCPU, "4")
	def(&w.Limits.MaxMemory, "8Gi")
	def(&w.Limits.MaxVolumeSize, "50Gi")
	if len(w.AllowedImages) == 0 && w.DefaultImage != "" {
		w.AllowedImages = []string{w.DefaultImage}
	}
	def(&c.SSH.DefaultUserCertTTL, Duration(8*time.Hour))
	def(&c.SSH.MaxUserCertTTL, Duration(7*24*time.Hour))
	def(&c.SSH.HostCertTTL, Duration(365*24*time.Hour))
	def(&c.SSH.HostCertRenewBefore, Duration(30*24*time.Hour))
	def(&c.SSH.CertRetention, Duration(7*24*time.Hour))
	def(&c.Auth.SessionTTL, Duration(12*time.Hour))
}

// Validate reports configuration that cannot work.
func (c *Config) Validate() error {
	var problems []string
	need := func(ok bool, msg string) {
		if !ok {
			problems = append(problems, msg)
		}
	}
	need(dnsLabelRe.MatchString(c.Namespace), "namespace must be a DNS label")
	need(domainRe.MatchString(c.BaseDomain), "baseDomain must be a DNS name such as podforge.localhost")
	need(hostRe.MatchString(c.External.Host), "external.host must be a host name or an IPv4 address")
	need(validPort(c.External.HTTPSPort) && validPort(c.External.SSHPort), "external.httpsPort and sshPort must be port numbers")
	need(userRe.MatchString(c.Workspaces.User), "workspaces.user must be a Unix user name")
	need(c.Workspaces.DefaultImage != "", "workspaces.defaultImage is required")
	for _, img := range append([]string{c.Workspaces.DefaultImage}, c.Workspaces.AllowedImages...) {
		need(img == "*" || imageRe.MatchString(img), fmt.Sprintf("%q is not a valid image reference", img))
	}
	need(c.Workspaces.MaxReplicas >= 1 && c.Workspaces.MaxReplicas <= 20, "workspaces.maxReplicas must be between 1 and 20")
	need(c.Workspaces.Defaults.Replicas >= 1 && c.Workspaces.Defaults.Replicas <= c.Workspaces.MaxReplicas,
		"workspaces.defaults.replicas must be between 1 and maxReplicas")
	need(c.Workspaces.UID > 0 && c.Workspaces.GID > 0, "workspaces.uid and gid must not be root")
	need(c.Workspaces.SSHPort > 1023 && c.Workspaces.HTTPPort > 1023 && c.Workspaces.SSHPort != c.Workspaces.HTTPPort,
		"workspaces.sshPort and httpPort must be distinct unprivileged ports")
	maxCPU, err := parseCPU(c.Workspaces.Limits.MaxCPU)
	need(err == nil, "workspaces.limits.maxCPU: "+errText(err))
	maxMem, err := parseBytes(c.Workspaces.Limits.MaxMemory)
	need(err == nil, "workspaces.limits.maxMemory: "+errText(err))
	maxVol, err := parseBytes(c.Workspaces.Limits.MaxVolumeSize)
	need(err == nil, "workspaces.limits.maxVolumeSize: "+errText(err))
	if cpu, err := parseCPU(c.Workspaces.Defaults.CPU); err != nil || cpu > maxCPU {
		problems = append(problems, "workspaces.defaults.cpu must be a CPU quantity not above limits.maxCPU")
	}
	if mem, err := parseBytes(c.Workspaces.Defaults.Memory); err != nil || mem > maxMem {
		problems = append(problems, "workspaces.defaults.memory must be a quantity not above limits.maxMemory")
	}
	if home, err := parseBytes(c.Workspaces.Defaults.HomeSize); err != nil || home > maxVol {
		problems = append(problems, "workspaces.defaults.homeSize must be a quantity not above limits.maxVolumeSize")
	}
	if c.Gateway.Enabled {
		parts := strings.Split(c.Gateway.HTTPGateway, "/")
		need(len(parts) == 2 && dnsLabelRe.MatchString(parts[0]) && dnsLabelRe.MatchString(parts[1]),
			"gateway.httpGateway must be namespace/name")
		need(c.Gateway.TLSCredentialName != "", "gateway.tlsCredentialName is required")
		need(c.Gateway.MinTLSVersion == "TLSV1_2" || c.Gateway.MinTLSVersion == "TLSV1_3", "gateway.minTLSVersion must be TLSV1_2 or TLSV1_3")
	}
	need(c.SSH.DefaultUserCertTTL.D() >= time.Minute && c.SSH.DefaultUserCertTTL <= c.SSH.MaxUserCertTTL,
		"ssh.defaultUserCertTTL must be between 1m and ssh.maxUserCertTTL")
	need(c.SSH.HostCertRenewBefore < c.SSH.HostCertTTL, "ssh.hostCertRenewBefore must be shorter than ssh.hostCertTTL")
	need(c.Auth.AdminTokenFile != "" && c.Auth.SessionKeyFile != "", "auth.adminTokenFile and auth.sessionKeyFile are required")
	if len(problems) > 0 {
		return errors.New("invalid configuration: " + strings.Join(problems, "; "))
	}
	return nil
}

func validPort(p int) bool { return p >= 1 && p <= 65535 }

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
