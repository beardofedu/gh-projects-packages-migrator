package packages

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os/exec"
	"regexp"
	"strings"
)

var imageNamePattern = regexp.MustCompile(`^[a-z0-9]+(?:(?:[._]|__|[-]+)[a-z0-9]+)*(?:/[a-z0-9]+(?:(?:[._]|__|[-]+)[a-z0-9]+)*)*$`)
var digestPattern = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
var tagPattern = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)

func containerLocation(raw string) (string, string, error) {
	u, err := checkedURL(raw)
	if err != nil || u.Scheme != "https" || u.RawQuery != "" || u.Fragment != "" {
		return "", "", errors.New("container registry URL must be HTTPS")
	}
	namespace := strings.Trim(u.Path, "/")
	if !imageNamePattern.MatchString(namespace) {
		return "", "", errors.New("container registry URL must include a lowercase destination namespace")
	}
	return u.Host + "/" + namespace, u.Host, nil
}

func (m *migrator) containerAuth(host string, ep Endpoint) (string, error) {
	credential := base64.StdEncoding.EncodeToString([]byte(ep.Username + ":" + ep.Token))
	data, _ := json.Marshal(map[string]any{"auths": map[string]any{host: map[string]string{"auth": credential}}})
	return m.stage(data)
}

func (m *migrator) prepareContainer(entry inventoryEntry) ([]operation, error) {
	command, err := exec.LookPath("skopeo")
	if err != nil {
		return nil, errors.New("container migration requires skopeo on PATH")
	}
	source, sourceHost, err := containerLocation(entry.source)
	if err != nil {
		return nil, err
	}
	target, targetHost, err := containerLocation(entry.target)
	if err != nil {
		return nil, err
	}
	name := entry.pkg.Name
	if !imageNamePattern.MatchString(name) {
		return nil, errors.New("invalid container package name")
	}
	sourceAuth, err := m.containerAuth(sourceHost, m.cfg.Source)
	if err != nil {
		return nil, err
	}
	targetAuth, err := m.containerAuth(targetHost, m.cfg.Target)
	if err != nil {
		return nil, err
	}
	var ops []operation
	for _, version := range entry.versions {
		if !digestPattern.MatchString(version.Name) {
			return nil, errors.New("container version name must be a sha256 manifest digest")
		}
		destinations := []string{"@" + version.Name}
		if len(version.Metadata.Container.Tags) != 0 {
			destinations = nil
			for _, tag := range version.Metadata.Container.Tags {
				if !tagPattern.MatchString(tag) {
					return nil, errors.New("invalid container tag")
				}
				destinations = append(destinations, ":"+tag)
			}
		}
		for _, suffix := range destinations {
			args := []string{
				"copy", "--all", "--preserve-digests",
				"--src-authfile", sourceAuth, "--dest-authfile", targetAuth,
				"docker://" + source + "/" + name + "@" + version.Name,
				"docker://" + target + "/" + name + suffix,
			}
			ops = append(ops, operation{
				description: fmt.Sprintf("copy container %q version %q", name, version.Name),
				apply: func(ctx context.Context) error {
					cmd := exec.CommandContext(ctx, command, args...)
					cmd.Stdout, cmd.Stderr, cmd.Stdin = io.Discard, io.Discard, nil
					if err := cmd.Run(); err != nil {
						if ctx.Err() != nil {
							return ctx.Err()
						}
						return errors.New("skopeo copy failed (tool output suppressed to protect credentials)")
					}
					return nil
				},
			})
		}
	}
	return ops, nil
}

// resolveResource accepts only same-origin registry service endpoints. Artifact
// downloads can redirect without credentials; publish URLs must never do so.
func resolveResource(base, resource string) (string, error) {
	u, err := url.Parse(resource)
	if err != nil {
		return "", errors.New("invalid registry resource URL")
	}
	parent, err := url.Parse(base)
	if err != nil {
		return "", errors.New("invalid registry base URL")
	}
	raw := parent.ResolveReference(u).String()
	if _, err := checkedURL(raw); err != nil || !sameOrigin(base, raw) {
		return "", errors.New("registry service resource must use the configured registry origin")
	}
	return raw, nil
}
