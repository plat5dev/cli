package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/plat5dev/cli/internal/controlplane"
	"github.com/plat5dev/cli/internal/fsutil"
	"github.com/spf13/cobra"
)

const savedPlanSchema = "plat5-plan/v1"

// savedPlanEnvelope is the typed file written by `plat5 plan -out` and detected
// by content in `plat5 apply` (C4-5).
type savedPlanEnvelope struct {
	Schema   string             `json:"schema"`
	Revision int64              `json:"revision"`
	Expect   map[string]any     `json:"expect"`
	Config   map[string]any     `json:"config"`
	Plan     *controlplane.Plan `json:"plan,omitempty"`
}

type planOptions struct {
	files            fileFlags
	cp               controlPlaneFlags
	out              string
	detailedExitcode bool
}

func newPlanCmd() *cobra.Command {
	opts := &planOptions{}
	cmd := &cobra.Command{
		Use:   "plan [-f file ...] [plat5.yml]",
		Short: "Show what applying the config would change (a dry run)",
		Long: `Show what applying the config would change: a dry run on the control plane.

  -f file               config file; repeatable to merge overlays (-f plat5.yml -f plat5.prod.yml)
  -out plan.json        also save a typed plat5-plan/v1 plan file (refused if blocked)
  --detailed-exitcode   exit 0 with no changes, 2 with changes, 1 on an error`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runPlan(cmd.Context(), opts, args)
		},
	}
	opts.files.addFlag(cmd)
	opts.cp.addFlags(cmd)
	cmd.Flags().StringVar(&opts.out, "out", "", "Save the plan to this file")
	cmd.Flags().BoolVar(&opts.detailedExitcode, "detailed-exitcode", false, "Exit 0 with no changes, 2 with changes, 1 on an error")
	return cmd
}

func runPlan(ctx context.Context, opts *planOptions, args []string) error {
	err := executePlan(ctx, opts, args)
	if err != nil && opts.detailedExitcode {
		var e exitError
		if !errors.As(err, &e) {
			fmt.Fprintln(os.Stderr, "Error:", err)
			return exitError{code: 1, silent: true}
		}
	}
	return err
}

func executePlan(ctx context.Context, opts *planOptions, args []string) error {
	paths, err := opts.files.resolvePaths(args, true)
	if err != nil {
		return err
	}
	cfg, err := loadValid(paths...)
	if err != nil {
		return err
	}
	client, err := opts.cp.resolveClient(ctx)
	if err != nil {
		return err
	}
	p, err := client.DryRunContext(ctx, cfg.Flat)
	if err != nil {
		return explain(cfg, err)
	}
	printPlan(os.Stdout, p)
	if opts.out != "" {
		if p.Summary.Blocked > 0 {
			return fmt.Errorf("cannot save a blocked plan (%d blocked): resolve blocked changes before saving", p.Summary.Blocked)
		}
		if err := writeSavedPlan(opts.out, cfg.Flat, p); err != nil {
			return err
		}
		fmt.Printf("\nSaved to %s. Apply it with: plat5 apply %s\n", opts.out, opts.out)
	}
	if opts.detailedExitcode && !p.IsEmpty() {
		return exitError{code: 2, silent: true}
	}
	return nil
}

// applyBody returns flat merged with the revision precondition for POST /apply.
func applyBody(flat map[string]any, revision int64) map[string]any {
	return applyBodyWithExpect(flat, map[string]any{"revision": revision})
}

func applyBodyWithExpect(flat, expect map[string]any) map[string]any {
	body := make(map[string]any, len(flat)+1)
	for k, v := range flat {
		body[k] = v
	}
	body["expect"] = expect
	return body
}

// writeSavedPlan writes a typed plat5-plan/v1 envelope atomically (C4-5).
func writeSavedPlan(path string, flat map[string]any, p *controlplane.Plan) error {
	if p == nil {
		return errors.New("nil plan")
	}
	if p.Summary.Blocked > 0 {
		return fmt.Errorf("cannot save a blocked plan (%d blocked)", p.Summary.Blocked)
	}
	env := savedPlanEnvelope{
		Schema:   savedPlanSchema,
		Revision: p.Revision,
		Expect:   map[string]any{"revision": p.Revision},
		Config:   flat,
		Plan:     p,
	}
	data, err := json.MarshalIndent(env, "", "  ")
	if err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(path, append(data, '\n'), 0o644)
}

var opSigns = map[string]string{"add": "+", "change": "~", "remove": "-"}

// printPlan writes the plan as Terraform does: + add, ~ change, - remove, each
// line with its changed fields as before → after, a service's expanded routes
// the same way, blocked lines with what's in the way, then the summary.
func printPlan(w io.Writer, p *controlplane.Plan) {
	if p.IsEmpty() {
		_, _ = fmt.Fprintf(w, "No changes. The deployment at revision %d matches the config.\n", p.Revision)
		return
	}
	_, _ = fmt.Fprintf(w, "Plan against revision %d:\n", p.Revision)
	for _, c := range p.Changes {
		_, _ = fmt.Fprintln(w)
		what := string(c.What)
		head := what
		if c.Name != "" && c.Name != what {
			head = what + " " + c.Name
		}
		printEntry(w, "  ", opSigns[string(c.Op)], head, c.Before, c.After)
		if c.Blocked != nil {
			nodes := "nodes"
			if c.Blocked.InTheWay.Nodes == 1 {
				nodes = "node"
			}
			note := fmt.Sprintf("BLOCKED (%s): %d %s in the way", c.Blocked.Reason, c.Blocked.InTheWay.Nodes, nodes)
			if len(c.Blocked.InTheWay.Sample) > 0 {
				note += ", e.g. " + strings.Join(c.Blocked.InTheWay.Sample, ", ")
			}
			_, _ = fmt.Fprintln(w, "      "+note)
		}
		for _, r := range c.Routes {
			printEntry(w, "      ", opSigns[string(r.Op)], r.Method+" "+r.Path, r.Before, r.After)
		}
	}
	s := p.Summary
	_, _ = fmt.Fprintf(w, "\nPlan: %d to add, %d to change, %d to remove.", s.Add, s.Change, s.Remove)
	if s.Blocked > 0 {
		_, _ = fmt.Fprintf(w, " %d blocked: nothing can apply until it's cleared.", s.Blocked)
	}
	_, _ = fmt.Fprintln(w)
}

// printEntry writes one plan line or route: its sign and head, then each field
// that differs, leaving out fields that are null or empty. A value that isn't
// an object, such as a setting's, goes on the head:
// ~ setting deletion_grace: "30d" → "7d".
func printEntry(w io.Writer, indent, sign, head string, before, after json.RawMessage) {
	bf, bObj := objectFields(before)
	af, aObj := objectFields(after)
	bf, af = setFields(bf), setFields(af)
	if (len(before) > 0 && !bObj) || (len(after) > 0 && !aObj) {
		_, _ = fmt.Fprintf(w, "%s%s %s: %s\n", indent, sign, head, beforeAfter(before, after))
		return
	}
	_, _ = fmt.Fprintf(w, "%s%s %s\n", indent, sign, head)
	inAfter := map[string]json.RawMessage{}
	for _, f := range af {
		inAfter[f.key] = f.raw
	}
	inBefore := map[string]bool{}
	for _, f := range bf {
		inBefore[f.key] = true
		if a, ok := inAfter[f.key]; ok {
			_, _ = fmt.Fprintf(w, "%s    ~ %s: %s\n", indent, f.key, beforeAfter(f.raw, a))
		} else {
			_, _ = fmt.Fprintf(w, "%s    - %s: %s\n", indent, f.key, formatValue(f.raw))
		}
	}
	for _, f := range af {
		if !inBefore[f.key] {
			_, _ = fmt.Fprintf(w, "%s    + %s: %s\n", indent, f.key, formatValue(f.raw))
		}
	}
}

// beforeAfter is "before → after", or the one side there is.
func beforeAfter(before, after json.RawMessage) string {
	switch {
	case len(before) == 0:
		return formatValue(after)
	case len(after) == 0:
		return formatValue(before)
	}
	return formatValue(before) + " → " + formatValue(after)
}

// field is one key of an object, in the order the server sent it.
type field struct {
	key string
	raw json.RawMessage
}

// objectFields is raw's keys in order, or false when raw isn't an object.
func objectFields(raw json.RawMessage) ([]field, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, false
	}
	var out []field
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return nil, false
		}
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, false
		}
		out = append(out, field{key: key.(string), raw: v})
	}
	return out, true
}

// setFields is fs without the fields that are null, "", [] or {}.
func setFields(fs []field) []field {
	var out []field
	for _, f := range fs {
		var c bytes.Buffer
		if json.Compact(&c, f.raw) == nil {
			switch c.String() {
			case "null", `""`, "[]", "{}":
				continue
			}
		}
		out = append(out, f)
	}
	return out
}

// formatValue writes a JSON value on one line, keys in order:
// {connect: "10s", read: "30s"}, ["organization", "project"].
func formatValue(raw json.RawMessage) string {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var b strings.Builder
	writeValue(dec, &b)
	return b.String()
}

func writeValue(dec *json.Decoder, b *strings.Builder) {
	tok, err := dec.Token()
	if err != nil {
		return
	}
	switch t := tok.(type) {
	case json.Delim:
		b.WriteRune(rune(t))
		for i := 0; dec.More(); i++ {
			if i > 0 {
				b.WriteString(", ")
			}
			if t == '{' {
				key, _ := dec.Token()
				fmt.Fprintf(b, "%s: ", key)
			}
			writeValue(dec, b)
		}
		end, _ := dec.Token()
		fmt.Fprint(b, end)
	case string:
		fmt.Fprintf(b, "%q", t)
	case nil:
		b.WriteString("null")
	default:
		fmt.Fprint(b, t)
	}
}
