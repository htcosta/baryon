package instance

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	"go.yaml.in/yaml/v3"
)

// sshKeyRe is the shape of an OpenSSH public key line: type, base64 body, optional comment.
var sshKeyRe = regexp.MustCompile(`^(ssh-[a-z0-9]+|ecdsa-sha2-nistp[0-9]+|sk-[a-z0-9@.-]+) [A-Za-z0-9+/]+={0,3}( [^\n\r]*)?$`)

// Validate catches mistakes before they cost a boot: an unparsable cloud-config is silently
// ignored by the guest, which then simply has no login.
func (c *CloudInit) Validate() error {
	var errs []error
	add := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }

	for field, v := range map[string]string{"user_data": c.UserData, "network_config": c.NetworkConfig} {
		if len(v) > MaxCloudInitData {
			add("%s is %d bytes, the limit is %d", field, len(v), MaxCloudInitData)
		}
		if strings.ContainsRune(v, 0) {
			add("%s contains a NUL byte", field)
		}
	}
	if strings.HasPrefix(c.UserData, "#cloud-config") {
		var doc map[string]any
		if err := yaml.Unmarshal([]byte(c.UserData), &doc); err != nil {
			add("user_data is not valid YAML: %v", err)
		}
	}
	if c.NetworkConfig != "" {
		var doc map[string]any
		if err := yaml.Unmarshal([]byte(c.NetworkConfig), &doc); err != nil {
			add("network_config is not valid YAML: %v", err)
		} else if doc == nil {
			add("network_config is empty YAML")
		}
	}
	for i, k := range c.SSHKeys {
		if !sshKeyRe.MatchString(k) {
			add("ssh_keys[%d] is not an OpenSSH public key line (type, base64, optional comment)", i)
		}
	}
	return errors.Join(errs...)
}
