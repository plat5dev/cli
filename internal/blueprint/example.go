package blueprint

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/plat5dev/cli/internal/config"
	"github.com/plat5dev/cli/internal/plat5yml"
	"github.com/plat5dev/cli/internal/routegen"
	"gopkg.in/yaml.v3"
)

// DefaultPlat5YML is the single canonical starting plat5.yml for `plat5 init`.
// Every integration and starter template works with it out of the box; edit
// plat5.yml and run `plat5 routes generate` anytime to reshape your hierarchy,
// roles, custom roles, policy claims, or rate limits.
const DefaultPlat5YML = `# Plat5 deployment config (https://plat5.com/docs/reference/config/plat5-yml).
deletion_grace: 30d
reserved_slugs: [new, settings, api, admin]

kinds:
  organization:
    path: /orgs/{organization}
    list_permission: "[[.Perm "organization" "read"]]"
  project:
    parent: organization
    path: /projects/{project}
    list_permission: "[[.Perm "project" "read"]]"
    bind_creator: false

roles:
  admin:
    permissions: ["*"]
    bindable_at: [organization, project]
  member:
    permissions: ["[[.Perm "organization" "read"]]"]
    bindable_at: [organization]
  developer:
    includes: [member]
    permissions:
      - "[[.Perm "project" "read"]]"
      - "[[.Perm "project" "write"]]"
      - "[[.Perm "project" "bindings" "read"]]"
    bindable_at: [organization, project]
  viewer:
    includes: [member]
    permissions: ["[[.Perm "project" "read"]]"]
    bindable_at: [organization, project]

creator_role: admin

rate_limits:
  standard: { requests: 100, window: 1s }
defaults:
  rate_limit: [standard]
`

// KindInfo describes one declared kind from plat5.yml for starter templates
// (services and consoles) to adapt automatically to any hierarchy.
type KindInfo struct {
	Name            string // e.g. "organization", "project"
	Parent          string // "" for root, else parent kind name
	Child           string // first direct child kind name ("" if leaf)
	ChildCollection string // collection segment of Child (e.g. "projects"), "" if leaf
	Collection      string // leading path segment without slash (e.g. "orgs", "projects")
	Path            string // e.g. "/orgs/{organization}"
	Label           string // e.g. "Organization", "Project"
	Plural          string // e.g. "Organizations", "Projects"
	IsRoot          bool
}

func buildKindInfos(plat5Bytes []byte) ([]KindInfo, []string, KindInfo) {
	rk, err := routegen.ReadKinds(plat5Bytes)
	if err != nil || len(rk) == 0 {
		return nil, nil, KindInfo{}
	}
	byName := make(map[string]routegen.Kind, len(rk))
	firstChild := make(map[string]routegen.Kind, len(rk))
	for _, k := range rk {
		byName[k.Name] = k
		if k.Parent != "" {
			if _, exists := firstChild[k.Parent]; !exists {
				firstChild[k.Parent] = k
			}
		}
	}
	depth := func(k routegen.Kind) int {
		d := 0
		seen := map[string]bool{k.Name: true}
		cur := k.Parent
		for cur != "" && !seen[cur] {
			seen[cur] = true
			parent, ok := byName[cur]
			if !ok {
				break
			}
			d++
			cur = parent.Parent
		}
		return d
	}
	ordered := append([]routegen.Kind(nil), rk...)
	sort.SliceStable(ordered, func(i, j int) bool {
		return depth(ordered[i]) < depth(ordered[j])
	})
	infos := make([]KindInfo, 0, len(ordered))
	names := make([]string, 0, len(ordered))
	for _, k := range ordered {
		col := strings.TrimPrefix(k.Collection(), "/")
		label := humanizeKind(k.Name)
		childName := ""
		childCol := ""
		if ch, ok := firstChild[k.Name]; ok {
			childName = ch.Name
			childCol = strings.TrimPrefix(ch.Collection(), "/")
		}
		infos = append(infos, KindInfo{
			Name:            k.Name,
			Parent:          k.Parent,
			Child:           childName,
			ChildCollection: childCol,
			Collection:      col,
			Path:            k.Path,
			Label:           label,
			Plural:          pluralizeLabel(label),
			IsRoot:          k.Root(),
		})
		names = append(names, k.Name)
	}
	root := infos[0]
	for _, inf := range infos {
		if inf.IsRoot {
			root = inf
			break
		}
	}
	return infos, names, root
}

func humanizeKind(name string) string {
	parts := strings.FieldsFunc(name, func(r rune) bool { return r == '_' || r == '-' })
	for i, p := range parts {
		if len(p) > 0 {
			parts[i] = strings.ToUpper(p[:1]) + p[1:]
		}
	}
	return strings.Join(parts, " ")
}

func pluralizeLabel(label string) string {
	if label == "" {
		return ""
	}
	lower := strings.ToLower(label)
	switch {
	case strings.HasSuffix(lower, "y") && len(label) > 1 && !strings.ContainsRune("aeiou", rune(lower[len(lower)-2])):
		return label[:len(label)-1] + "ies"
	case strings.HasSuffix(lower, "s") || strings.HasSuffix(lower, "x") || strings.HasSuffix(lower, "ch") || strings.HasSuffix(lower, "sh"):
		return label + "es"
	default:
		return label + "s"
	}
}

func authzFlagsFromPlat5(plat5Bytes []byte) (hasAuthorizer, managesRoles bool) {
	hasAuthorizer = routegen.HasExternalAuthorizer(plat5Bytes)
	managesRoles = !hasAuthorizer || routegen.HasRoles(plat5Bytes)
	return hasAuthorizer, managesRoles
}

// BuildExample creates a Plan that copies a standalone runnable example directory
// and stamps project_id, versions, and source overrides into plat5.local.yml.
func BuildExample(spec Spec, exampleDir, exampleRef string) (*Plan, error) {
	if spec.ProjectID == "" {
		spec.ProjectID = "my-app"
	}

	files := map[string]FileOp{}
	serviceFiles := map[string][]byte{}
	var plat5Bytes []byte
	var localBytes []byte

	err := filepath.WalkDir(exampleDir, func(src string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(exampleDir, src)
		if err != nil || rel == "." {
			return err
		}
		slashRel := filepath.ToSlash(rel)
		if shouldSkipExampleEntry(slashRel, d.IsDir()) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() || !d.Type().IsRegular() {
			return nil
		}
		data, err := os.ReadFile(src)
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		switch slashRel {
		case config.ConfigFileName:
			plat5Bytes = data
		case config.FileName:
			localBytes = data
		default:
			if strings.HasPrefix(slashRel, "services/") && strings.HasSuffix(slashRel, ".yml") {
				serviceFiles[slashRel] = data
			}
		}
		files[slashRel] = FileOp{
			Kind:    OpCreate,
			Path:    slashRel,
			Data:    data,
			Mode:    info.Mode().Perm(),
			Summary: "from example " + exampleRef,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(plat5Bytes) == 0 {
		return nil, fmt.Errorf("example %s: missing %s", exampleRef, config.ConfigFileName)
	}
	if err := validateAssembledPlat5(plat5Bytes, serviceFiles); err != nil {
		return nil, fmt.Errorf("example %s: %w", exampleRef, err)
	}

	// Stamp project_id, cli floor, versions, and source into plat5.local.yml.
	if len(localBytes) == 0 {
		localBytes = baseLocalYML(spec, true)
	} else {
		patch := map[string]any{
			"project_id": spec.ProjectID,
		}
		var head struct {
			CLI string `yaml:"cli"`
		}
		_ = yaml.Unmarshal(localBytes, &head)
		curCLI := strings.TrimSpace(head.CLI)
		if curCLI == "" || (config.IsValidCLIConstraint(curCLI) && !config.MinVersionAtLeast(curCLI, config.SchemaVersion)) {
			patch["cli"] = ">=" + config.SchemaVersion
		}
		if len(spec.Sources) > 0 {
			srcMap := map[string]any{}
			for _, k := range config.Sources {
				if v := spec.Sources[k]; v != "" {
					srcMap[k] = v
				}
			}
			patch["source"] = srcMap
			if len(spec.Versions) == 0 {
				patch["versions"] = nil
			}
		}
		if len(spec.Versions) > 0 {
			verMap := map[string]any{}
			for _, k := range config.Sources {
				if v := spec.Versions[k]; v != "" {
					verMap[k] = v
				}
			}
			patch["versions"] = verMap
			if len(spec.Sources) == 0 {
				patch["source"] = nil
			}
		}
		localBytes, err = MergeYAMLNode(localBytes, patch)
		if err != nil {
			return nil, fmt.Errorf("stamp %s: %w", config.FileName, err)
		}
	}
	if _, err := config.Parse(localBytes); err != nil {
		return nil, fmt.Errorf("example %s: %s invalid: %w", exampleRef, config.FileName, err)
	}
	files[config.FileName] = FileOp{
		Kind:    OpCreate,
		Path:    config.FileName,
		Data:    localBytes,
		Mode:    0o644,
		Summary: "local stack config",
	}

	paths := make([]string, 0, len(files))
	for rel := range files {
		paths = append(paths, rel)
	}
	sort.Strings(paths)
	ops := make([]FileOp, 0, len(paths))
	for _, rel := range paths {
		ops = append(ops, files[rel])
	}
	return &Plan{
		Ops:          ops,
		ReproduceCmd: fmt.Sprintf("plat5 init %s --example %s", spec.ProjectID, exampleRef),
	}, nil
}

// ValidateExampleDir validates that a standalone example directory has a schema-valid
// plat5.yml, valid referenced services/*.yml, and parseable plat5.local.yml (if present).
func ValidateExampleDir(dir string) error {
	plat5Bytes, err := os.ReadFile(filepath.Join(dir, config.ConfigFileName))
	if err != nil {
		return fmt.Errorf("read %s: %w", config.ConfigFileName, err)
	}
	var top map[string]any
	if err := yaml.Unmarshal(plat5Bytes, &top); err != nil {
		return fmt.Errorf("parse %s: %w", config.ConfigFileName, err)
	}
	svcFiles := map[string][]byte{}
	listed, err := plat5yml.ServiceFiles(top, config.ConfigFileName)
	if err != nil {
		return err
	}
	for _, rel := range listed {
		raw, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)))
		if err != nil {
			return fmt.Errorf("read %s: %w", rel, err)
		}
		svcFiles[filepath.ToSlash(filepath.Clean(rel))] = raw
	}
	if err := validateAssembledPlat5(plat5Bytes, svcFiles); err != nil {
		return err
	}
	if localBytes, err := os.ReadFile(filepath.Join(dir, config.FileName)); err == nil {
		if _, err := config.Parse(localBytes); err != nil {
			return fmt.Errorf("%s: %w", config.FileName, err)
		}
	}
	return nil
}

func shouldSkipExampleEntry(slashRel string, isDir bool) bool {
	parts := strings.Split(slashRel, "/")
	base := parts[len(parts)-1]
	if isDir {
		switch base {
		case ".git", "node_modules", "dist", ".astro", ".vite":
			return true
		}
		return false
	}
	if base == config.DefaultEnvFile || base == ".DS_Store" {
		return true
	}
	if strings.HasSuffix(base, ".db") || strings.HasSuffix(base, ".db-shm") || strings.HasSuffix(base, ".db-wal") || strings.HasSuffix(base, ".sqlite") {
		return true
	}
	return false
}
