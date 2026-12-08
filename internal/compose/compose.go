// Package compose runs docker compose for one project.
package compose

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Runner runs docker compose for one project.
type Runner struct {
	// Context cancels in-flight compose invocations (defaults to context.Background()).
	Context context.Context
	// Dir is the project directory: relative paths in Files resolve against it.
	Dir         string
	ProjectName string
	// Files are compose files, in merge order. Empty: the directory's default file.
	Files []string
	// Env is applied to every invocation, over the process environment.
	Env []string
	// StripEnv names environment variables to remove from both the inherited
	// process environment and Env before invoking docker compose.
	StripEnv []string
	// Quiet sends output nowhere; for probes.
	Quiet bool
	// Output, when set, takes stdout and stderr in place of the terminal.
	Output io.Writer
}

func (r Runner) ctx() context.Context {
	if r.Context != nil {
		return r.Context
	}
	return context.Background()
}

func (r Runner) args(args ...string) []string {
	all := []string{"compose"}
	if r.ProjectName != "" {
		all = append(all, "-p", r.ProjectName)
	}
	if r.Dir != "" {
		all = append(all, "--project-directory", r.Dir)
	}
	for _, f := range r.Files {
		all = append(all, "-f", f)
	}
	return append(all, args...)
}

func (r Runner) cmd(args ...string) *exec.Cmd {
	c := exec.CommandContext(r.ctx(), "docker", r.args(args...)...)
	c.Dir = r.Dir
	switch {
	case r.Quiet:
	case r.Output != nil:
		c.Stdout = r.Output
		c.Stderr = r.Output
	default:
		c.Stdout = os.Stdout
		c.Stderr = os.Stderr
		c.Stdin = os.Stdin
	}
	if len(r.Env) > 0 || len(r.StripEnv) > 0 {
		c.Env = r.EffectiveEnv()
	}
	return c
}

// EffectiveEnv returns the exact environment passed to docker compose when
// Env or StripEnv is set: os.Environ() with StripEnv keys removed and Env overlaid.
func (r Runner) EffectiveEnv() []string {
	return overlayEnv(os.Environ(), r.Env, r.StripEnv)
}

// overlayEnv returns base with strip keys removed and overlay keys replaced.
// Strip wins over both base and overlay so stripped secrets never leak from
// os.Environ(). Overlay wins over base, and duplicate overlay keys keep the last.
func overlayEnv(base, overlay, strip []string) []string {
	stripped := make(map[string]bool, len(strip))
	for _, k := range strip {
		if k != "" {
			stripped[k] = true
		}
	}
	over := make(map[string]string, len(overlay))
	order := make([]string, 0, len(overlay))
	for _, e := range overlay {
		k, v, ok := strings.Cut(e, "=")
		if !ok || k == "" || stripped[k] {
			continue
		}
		if _, seen := over[k]; !seen {
			order = append(order, k)
		}
		over[k] = v
	}
	out := make([]string, 0, len(base)+len(order))
	for _, e := range base {
		if k, _, ok := strings.Cut(e, "="); ok {
			if stripped[k] {
				continue
			}
			if _, drop := over[k]; drop {
				continue
			}
		}
		out = append(out, e)
	}
	for _, k := range order {
		out = append(out, k+"="+over[k])
	}
	return out
}

// UpOptions are docker compose up flags.
type UpOptions struct {
	Build         bool
	NoBuild       bool
	Wait          time.Duration
	RemoveOrphans bool
	Services      []string
}

func (r Runner) upArgs(o UpOptions) []string {
	args := []string{"up", "-d"}
	if o.Build {
		args = append(args, "--build")
	} else if o.NoBuild {
		args = append(args, "--no-build")
	}
	if o.Wait > 0 {
		secs := int(o.Wait.Seconds())
		if secs < 1 {
			secs = 1
		}
		args = append(args, "--wait", "--wait-timeout", strconv.Itoa(secs))
	}
	if o.RemoveOrphans {
		args = append(args, "--remove-orphans")
	}
	if len(o.Services) > 0 {
		args = append(args, "--")
		args = append(args, o.Services...)
	}
	return args
}

// Up runs docker compose up -d.
func (r Runner) Up(o UpOptions) error {
	return run(r.cmd(r.upArgs(o)...))
}

// Remove stops and removes the named services' containers. Their volumes are kept.
// Passing no services is a safe no-op.
func (r Runner) Remove(services ...string) error {
	if len(services) == 0 {
		return nil
	}
	args := append([]string{"rm", "--stop", "--force", "--"}, services...)
	return run(r.cmd(args...))
}

func outputWithStderr(c *exec.Cmd, label string) ([]byte, error) {
	c.Stdout = nil
	c.Stderr = nil
	out, err := c.Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && len(ee.Stderr) > 0 {
			return nil, fmt.Errorf("%s: %s", label, strings.TrimSpace(string(ee.Stderr)))
		}
		return nil, fmt.Errorf("%s: %w", label, err)
	}
	return out, nil
}

// MissingImages is the images the project pulls (not builds) that aren't local yet.
func (r Runner) MissingImages() ([]string, error) {
	out, err := outputWithStderr(r.cmd("config", "--format", "json"), "docker compose config")
	if err != nil {
		return nil, err
	}
	var cfg struct {
		Services map[string]struct {
			Image string          `json:"image"`
			Build json.RawMessage `json:"build"`
		} `json:"services"`
	}
	if err := json.Unmarshal(out, &cfg); err != nil {
		return nil, fmt.Errorf("docker compose config: %w", err)
	}
	seen := map[string]bool{}
	var missing []string
	for _, svc := range cfg.Services {
		trimmedBuild := bytes.TrimSpace(svc.Build)
		hasBuild := len(trimmedBuild) > 0 && !bytes.Equal(trimmedBuild, []byte("null"))
		if svc.Image == "" || hasBuild || seen[svc.Image] {
			continue
		}
		seen[svc.Image] = true
		if exec.CommandContext(r.ctx(), "docker", "image", "inspect", "--", svc.Image).Run() != nil {
			missing = append(missing, svc.Image)
		}
	}
	sort.Strings(missing)
	return missing, nil
}

// Pull runs docker compose pull for the images the project doesn't build.
func (r Runner) Pull() error {
	return run(r.cmd("pull", "--ignore-buildable"))
}

// Down runs docker compose down. Volumes are kept.
func (r Runner) Down() error {
	return run(r.cmd("down", "--remove-orphans"))
}

// DownVolumes runs docker compose down and deletes the project's volumes.
func (r Runner) DownVolumes() error {
	return run(r.cmd("down", "--remove-orphans", "--volumes"))
}

// RemoveProjectVolumes removes any leftover Docker volumes labeled with
// com.docker.compose.project=<project> (e.g. volumes created by modules that
// were later disabled in plat5.local.yml before running `plat5 reset`).
func RemoveProjectVolumes(ctx context.Context, project string) error {
	if project == "" {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	out, err := exec.CommandContext(ctx, "docker", "volume", "ls", "-q", "--filter", "label=com.docker.compose.project="+project).Output()
	if err != nil {
		return fmt.Errorf("list docker volumes for %s: %w", project, err)
	}
	var vols []string
	for _, line := range strings.Split(string(out), "\n") {
		if v := strings.TrimSpace(line); v != "" {
			vols = append(vols, v)
		}
	}
	if len(vols) == 0 {
		return nil
	}
	args := append([]string{"volume", "rm", "--"}, vols...)
	c := exec.CommandContext(ctx, "docker", args...)
	if rmOut, err := c.CombinedOutput(); err != nil {
		return fmt.Errorf("remove docker volumes for %s: %s (%w)", project, strings.TrimSpace(string(rmOut)), err)
	}
	return nil
}

// Logs runs docker compose logs.
func (r Runner) Logs(follow bool, services ...string) error {
	args := []string{"logs"}
	if follow {
		args = append(args, "-f")
	}
	if len(services) > 0 {
		args = append(args, "--")
		args = append(args, services...)
	}
	return run(r.cmd(args...))
}

// Ps returns docker compose ps stdout as a table (without mixing compose warnings from stderr).
func (r Runner) Ps() (string, error) {
	out, err := outputWithStderr(r.cmd("ps", "-a", "--format", "table {{.Service}}\t{{.Status}}\t{{.Ports}}"), "docker compose ps")
	if err != nil {
		return "", err
	}
	return string(out), nil
}

// Running reports whether the project has a running container.
func Running(project string) bool {
	if project == "" {
		return false
	}
	out, err := exec.Command("docker", "ps", "-q", "--filter", "label=com.docker.compose.project="+project).Output()
	return err == nil && len(strings.TrimSpace(string(out))) > 0
}

// publishedRE matches a host port, or a range docker collapsed consecutive ports
// into: "127.0.0.1:4317-4318->4317-4318/tcp".
var publishedRE = regexp.MustCompile(`:(\d+)(?:-(\d+))?->`)

// PublishedPorts is the host ports a project's running containers publish.
func PublishedPorts(project string) map[int]bool {
	out, err := exec.Command("docker", "ps", "--filter", "label=com.docker.compose.project="+project, "--format", "{{.Ports}}").Output()
	if err != nil {
		return nil
	}
	return parsePublished(string(out))
}

// ServiceNetworks is each service in the project's files, with the networks it
// is on, from docker compose config. Nothing has to be running.
func (r Runner) ServiceNetworks() (map[string][]string, error) {
	out, err := outputWithStderr(r.cmd("config", "--format", "json"), "docker compose config")
	if err != nil {
		return nil, err
	}
	return parseConfigNetworks(out)
}

func parseConfigNetworks(data []byte) (map[string][]string, error) {
	var cfg struct {
		Services map[string]struct {
			Networks map[string]any `json:"networks"`
		} `json:"services"`
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("docker compose config: %w", err)
	}
	out := make(map[string][]string, len(cfg.Services))
	for name, svc := range cfg.Services {
		nets := make([]string, 0, len(svc.Networks))
		for n := range svc.Networks {
			nets = append(nets, n)
		}
		sort.Strings(nets)
		out[name] = nets
	}
	return out, nil
}

// PortProjects is the compose project of each host port a running container
// publishes.
func PortProjects() map[int]string {
	out, err := exec.Command("docker", "ps", "--filter", "label=com.docker.compose.project", "--format", `{{.Label "com.docker.compose.project"}}	{{.Ports}}`).Output()
	if err != nil {
		return nil
	}
	return parsePortProjects(string(out))
}

func parsePortProjects(s string) map[int]string {
	owners := map[int]string{}
	for _, line := range strings.Split(s, "\n") {
		project, published, ok := strings.Cut(line, "\t")
		if !ok || project == "" {
			continue
		}
		for p := range parsePublished(published) {
			owners[p] = project
		}
	}
	return owners
}

func parsePublished(s string) map[int]bool {
	ports := map[int]bool{}
	for _, m := range publishedRE.FindAllStringSubmatch(s, -1) {
		lo, err := strconv.Atoi(m[1])
		if err != nil {
			continue
		}
		hi := lo
		if m[2] != "" {
			if hi, err = strconv.Atoi(m[2]); err != nil || hi < lo {
				continue
			}
		}
		for p := lo; p <= hi; p++ {
			ports[p] = true
		}
	}
	return ports
}

func run(c *exec.Cmd) error {
	if err := c.Run(); err != nil {
		return fmt.Errorf("docker %s: %w", strings.Join(c.Args[1:], " "), err)
	}
	return nil
}

// DockerAvailable checks for docker, a running daemon, and the compose plugin.
func DockerAvailable() error {
	if _, err := exec.LookPath("docker"); err != nil {
		return fmt.Errorf("docker not found. Install Docker Desktop (or Docker Engine) first")
	}
	if out, err := exec.Command("docker", "info", "--format", "{{.ServerVersion}}").CombinedOutput(); err != nil {
		return fmt.Errorf("docker is not running: %s", strings.TrimSpace(string(out)))
	}
	if out, err := exec.Command("docker", "compose", "version").CombinedOutput(); err != nil {
		return fmt.Errorf("docker compose not available: %s", strings.TrimSpace(string(out)))
	}
	return nil
}
