package blueprint

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/plat5dev/cli/internal/fsutil"
	"github.com/plat5dev/cli/internal/plugin"
)

// OpKind describes what a FileOp does.
type OpKind string

const (
	OpCreate OpKind = "create"
	OpUpdate OpKind = "update"
)

// FileOp is one file write planned by Build.
type FileOp struct {
	Kind           OpKind
	Path           string // project-relative slash path
	Data           []byte
	Mode           os.FileMode
	Summary        string
	AllowDotGitHub bool
}

// Plan is the validated output of Build.
type Plan struct {
	Ops          []FileOp
	Next         []string
	Warnings     []string
	ReproduceCmd string
}

// FormatDryRun renders a human-readable summary of the plan.
func (p *Plan) FormatDryRun() string {
	var b strings.Builder
	for _, op := range p.Ops {
		sym := "+"
		if op.Kind == OpUpdate {
			sym = "~"
		}
		if op.Summary != "" {
			fmt.Fprintf(&b, "  %s %-36s (%s)\n", sym, op.Path, op.Summary)
		} else {
			fmt.Fprintf(&b, "  %s %s\n", sym, op.Path)
		}
	}
	for _, w := range p.Warnings {
		fmt.Fprintf(&b, "  ! %s\n", w)
	}
	return b.String()
}

// Apply writes every FileOp in the plan atomically under dir, rejecting
// traversal, symlink escapes, .git targets, and unauthorized .github targets.
// If a write fails partway through, newly-created files are cleaned up and
// any remaining partial state is reported in the returned error.
func (p *Plan) Apply(dir string, force bool) ([]string, error) {
	absRoot, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	// Pre-flight all ops before modifying disk.
	targets := make([]string, len(p.Ops))
	for i, op := range p.Ops {
		allowGH := op.AllowDotGitHub
		if err := plugin.ValidateSafeRelPath("plan path", op.Path, allowGH, false); err != nil {
			return nil, fmt.Errorf("plan path %q: %w", op.Path, err)
		}
		target := filepath.Join(absRoot, filepath.FromSlash(op.Path))
		_, slashRealRel, err := fsutil.ResolveNoSymlinkTarget(absRoot, target)
		if err != nil {
			return nil, fmt.Errorf("plan path %q: %w", op.Path, err)
		}
		if err := plugin.ValidateSafeRelPath("plan path", slashRealRel, allowGH, false); err != nil {
			return nil, fmt.Errorf("plan path %q (resolves to %q): %w", op.Path, slashRealRel, err)
		}
		if !force && op.Kind == OpCreate {
			if _, err := os.Lstat(target); err == nil {
				return nil, fmt.Errorf("%s already exists (--force to overwrite)", op.Path)
			}
		}
		targets[i] = target
	}

	var (
		written []string
		created []string
	)
	for i, op := range p.Ops {
		target := targets[i]
		mode := op.Mode
		if mode == 0 {
			mode = 0o644
		}
		if mode != 0o600 {
			mode = fsutil.SafeFilePerm(mode)
		}
		if err := fsutil.WriteFileAtomicWithDirMode(target, op.Data, mode, 0o755); err != nil {
			// Roll back newly created files so a failed apply leaves minimal debris.
			for j := len(created) - 1; j >= 0; j-- {
				_ = os.Remove(created[j])
			}
			if len(written) > 0 {
				return written, fmt.Errorf("write %s: %w (rolled back %d newly created files; %d files were touched before failure)", op.Path, err, len(created), len(written))
			}
			return nil, fmt.Errorf("write %s: %w", op.Path, err)
		}
		if mode == 0o600 {
			_ = os.Chmod(target, 0o600)
		}
		written = append(written, op.Path)
		if op.Kind == OpCreate {
			created = append(created, target)
		}
	}
	return written, nil
}
