package provisioner

import (
	"errors"
	"fmt"
	"path"
	"regexp"
	"strconv"
	"strings"
)

var (
	dnsLabelRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	domainRe   = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)+$`)
	// A host name or IPv4 address users type or paste: it ends up in URLs and
	// in the ssh client configuration shown in the dashboard.
	hostRe = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]{0,251}[A-Za-z0-9])?$`)
	// A Unix login name.
	userRe  = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)
	imageRe = regexp.MustCompile(`^[a-z0-9][a-zA-Z0-9._/:@-]{0,254}$`)

	// Workspace names become StatefulSet, Service and host names with a
	// "-<ordinal>" suffix, so they are kept short and must start with a letter.
	workspaceNameRe = regexp.MustCompile(`^[a-z]([a-z0-9-]{0,22}[a-z0-9])?$`)
	volumeNameRe    = regexp.MustCompile(`^[a-z]([a-z0-9-]{0,38}[a-z0-9])?$`)
	labelTextRe     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._@-]{0,47}$`)
	certIDRe        = regexp.MustCompile(`^[a-f0-9]{10}$`)
	mountPathRe     = regexp.MustCompile(`^/[A-Za-z0-9._/-]{1,200}$`)

	cpuRe   = regexp.MustCompile(`^([1-9][0-9]{0,4}m|[1-9][0-9]?)$`)
	bytesRe = regexp.MustCompile(`^([1-9][0-9]{0,5})(Mi|Gi)$`)
)

// parseCPU returns millicores for quantities like "250m" or "2".
func parseCPU(s string) (int64, error) {
	if !cpuRe.MatchString(s) {
		return 0, errors.New(`CPU must look like "500m" or "2"`)
	}
	if strings.HasSuffix(s, "m") {
		return strconv.ParseInt(strings.TrimSuffix(s, "m"), 10, 64)
	}
	n, err := strconv.ParseInt(s, 10, 64)
	return n * 1000, err
}

// parseBytes returns bytes for quantities like "512Mi" or "2Gi". Only binary
// suffixes are accepted so that what the user types is what Kubernetes stores.
func parseBytes(s string) (int64, error) {
	m := bytesRe.FindStringSubmatch(s)
	if m == nil {
		return 0, errors.New(`size must look like "512Mi" or "2Gi"`)
	}
	n, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil {
		return 0, err
	}
	if m[2] == "Gi" {
		return n << 30, nil
	}
	return n << 20, nil
}

func formatMi(b int64) string { return strconv.FormatInt(b>>20, 10) + "Mi" }

func validateWorkspaceName(name string) error {
	if !workspaceNameRe.MatchString(name) {
		return badRequest("name must be 1-24 characters: lower case letters, digits and '-', starting with a letter and ending with a letter or digit")
	}
	return nil
}

func validateVolumeName(name string) error {
	if !volumeNameRe.MatchString(name) {
		return badRequest("volume name must be 1-40 characters: lower case letters, digits and '-', starting with a letter and ending with a letter or digit")
	}
	return nil
}

// Paths that belong to the image or to podforge itself. A volume mounted
// there would break the pod or shadow its SSH trust configuration.
var protectedMountPrefixes = []string{
	"/bin", "/boot", "/dev", "/etc", "/lib", "/lib32", "/lib64", "/libx32", "/proc",
	"/root", "/run", "/sbin", "/sys", "/tmp", "/usr", "/var/run", "/opt/podforge",
}

func (c *Config) homeDir() string { return "/home/" + c.Workspaces.User }

func (c *Config) validateMountPath(p string) error {
	if !mountPathRe.MatchString(p) {
		return badRequest("mount path must be an absolute path made of letters, digits, '.', '_', '-' and '/'")
	}
	if path.Clean(p) != p {
		return badRequest("mount path must be normalised (no '..', '//' or trailing '/')")
	}
	if p == c.homeDir() || p == "/home" {
		return badRequest("mount path %s is the workspace home volume; choose a sub-directory such as %s/data", p, c.homeDir())
	}
	for _, pre := range protectedMountPrefixes {
		if p == pre || strings.HasPrefix(p, pre+"/") {
			return badRequest("mount path %s is reserved for the system; use for example /data or /workspace", p)
		}
	}
	return nil
}

func (c *Config) validateImage(image string) error {
	for _, allowed := range c.Workspaces.AllowedImages {
		if allowed == image || (allowed == "*" && imageRe.MatchString(image)) {
			return nil
		}
	}
	return badRequest("image %q is not in the list of allowed workspace images", image)
}

func (c *Config) validateResources(cpu, memory string) error {
	maxCPU, _ := parseCPU(c.Workspaces.Limits.MaxCPU)
	maxMem, _ := parseBytes(c.Workspaces.Limits.MaxMemory)
	milli, err := parseCPU(cpu)
	if err != nil {
		return badRequest("cpu: %v", err)
	}
	if milli < 50 || milli > maxCPU {
		return badRequest("cpu must be between 50m and %s", c.Workspaces.Limits.MaxCPU)
	}
	mem, err := parseBytes(memory)
	if err != nil {
		return badRequest("memory: %v", err)
	}
	if mem < 64<<20 || mem > maxMem {
		return badRequest("memory must be between 64Mi and %s", c.Workspaces.Limits.MaxMemory)
	}
	return nil
}

func (c *Config) validateSize(field, size string) error {
	maxVol, _ := parseBytes(c.Workspaces.Limits.MaxVolumeSize)
	b, err := parseBytes(size)
	if err != nil {
		return badRequest("%s: %v", field, err)
	}
	if b < 64<<20 || b > maxVol {
		return badRequest("%s must be between 64Mi and %s", field, c.Workspaces.Limits.MaxVolumeSize)
	}
	return nil
}

// APIError is an error with an HTTP status that is safe to show to the user.
type APIError struct {
	Status  int
	Message string
}

func (e *APIError) Error() string { return e.Message }

func apiError(status int, format string, a ...any) *APIError {
	return &APIError{Status: status, Message: fmt.Sprintf(format, a...)}
}

func badRequest(format string, a ...any) *APIError { return apiError(400, format, a...) }
func notFound(format string, a ...any) *APIError   { return apiError(404, format, a...) }
func conflict(format string, a ...any) *APIError   { return apiError(409, format, a...) }
