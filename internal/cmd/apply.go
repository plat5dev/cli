package cmd

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/plat5dev/cli/internal/controlplane"
	"github.com/plat5dev/cli/internal/prompt"
	"github.com/spf13/cobra"
)

type applyOptions struct {
	files       fileFlags
	cp          controlPlaneFlags
	autoApprove bool
	reason      string
	ref         string
}

func newApplyCmd() *cobra.Command {
	opts := &applyOptions{}
	cmd := &cobra.Command{
		Use:   "apply [-f file ...] [plat5.yml | plan.json]",
		Short: "Plan, confirm, and apply the config",
		Long: `Plan, show the diff, ask to confirm, and apply. Then wait up to 10 seconds
for the gateway's replicas to load the new revision, and say where they stand.
A replica that refused it exits 1, though the revision is applied.

Against a local loopback stack, plat5.local.yml's control-plane URL and
admin_token (default dev-admin-token) are used automatically. Remote control
planes require explicit credentials (plat5 login, --token, --token-file,
--token-cmd, or CI OIDC).

Pass -f multiple times to merge environment overlays (plat5 apply -f plat5.yml -f plat5.prod.yml).
A saved plan (plat5 plan -out plan.json) is detected by its plat5-plan/v1 header
and applies with no prompt. --auto-approve skips the prompt. A blocked plan never applies.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runApply(cmd.Context(), opts, args)
		},
	}
	opts.files.addFlag(cmd)
	opts.cp.addFlags(cmd)
	cmd.Flags().BoolVar(&opts.autoApprove, "auto-approve", false, "Apply without the prompt")
	cmd.Flags().StringVar(&opts.reason, "reason", "", "Optional change reason recorded on the revision (X-Plat5-Change-Reason)")
	cmd.Flags().StringVar(&opts.ref, "ref", "", "Optional change reference such as a git SHA or PR URL (X-Plat5-Change-Ref; auto-detected in CI)")
	return cmd
}

func resolveApplyOptions(opts *applyOptions) controlplane.ApplyOptions {
	ref := opts.ref
	if ref == "" {
		ref = firstNonEmpty(os.Getenv("GITHUB_SHA"), os.Getenv("CI_COMMIT_SHA"))
	}
	return controlplane.ApplyOptions{
		Reason: opts.reason,
		Ref:    ref,
	}
}

// readSavedPlan inspects file content to detect a typed plat5-plan/v1 saved
// plan envelope (C4-5), independent of filename extension.
func readSavedPlan(path string) (*savedPlanEnvelope, bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, false, err
	}
	trimmed := bytes.TrimSpace(data)
	isJSONExt := strings.EqualFold(filepath.Ext(path), ".json")
	if len(trimmed) == 0 || trimmed[0] != '{' {
		if isJSONExt {
			return nil, false, fmt.Errorf("%s: not a valid %s saved plan JSON file; create one with \"plat5 plan -out %s\"", path, savedPlanSchema, path)
		}
		return nil, false, nil
	}

	var probe map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &probe); err != nil {
		if isJSONExt {
			return nil, false, fmt.Errorf("%s: %w", path, err)
		}
		return nil, false, nil
	}
	rawSchema, hasSchema := probe["schema"]
	if !hasSchema {
		if isJSONExt {
			return nil, false, fmt.Errorf("%s: missing %q header; create a saved plan with \"plat5 plan -out %s\"", path, savedPlanSchema, path)
		}
		return nil, false, nil
	}
	var schema string
	if err := json.Unmarshal(rawSchema, &schema); err != nil {
		return nil, false, fmt.Errorf("%s: invalid schema field: %w", path, err)
	}
	if schema != savedPlanSchema {
		return nil, false, fmt.Errorf("%s: unsupported saved plan schema %q (expected %q)", path, schema, savedPlanSchema)
	}

	var env savedPlanEnvelope
	if err := json.Unmarshal(trimmed, &env); err != nil {
		return nil, false, fmt.Errorf("%s: decode saved plan: %w", path, err)
	}
	if env.Config == nil || env.Expect == nil {
		return nil, false, fmt.Errorf("%s: malformed %s saved plan (missing config or expect)", path, savedPlanSchema)
	}
	if env.Plan != nil && env.Plan.Summary.Blocked > 0 {
		return nil, false, fmt.Errorf("%s: saved plan contains %d blocked changes; nothing applied", path, env.Plan.Summary.Blocked)
	}
	return &env, true, nil
}

func runApply(ctx context.Context, opts *applyOptions, args []string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if len(opts.files.files) > 0 && len(args) > 0 {
		return fmt.Errorf("cannot combine -f with a positional file argument")
	}

	if len(args) == 1 {
		env, isPlan, err := readSavedPlan(args[0])
		if err != nil {
			return err
		}
		if isPlan {
			client, err := opts.cp.resolveClient(ctx)
			if err != nil {
				return err
			}
			body := applyBodyWithExpect(env.Config, env.Expect)
			applied, err := client.ApplyConfigContext(ctx, body, resolveApplyOptions(opts))
			if err != nil {
				return explain(nil, err)
			}
			fmt.Printf("Applied revision %d.\n", applied.Revision)
			return reportGateway(ctx, client, applied.Revision, os.Stdout, "")
		}
	}

	// Mutating apply stays CWD-explicit (never walks up to a parent plat5.yml).
	paths, err := opts.files.resolvePaths(args, false)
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
	if p.IsEmpty() {
		return nil
	}
	if p.Summary.Blocked > 0 {
		return fmt.Errorf("the plan has blocked changes; nothing applied")
	}
	if !opts.autoApprove {
		if !prompt.Interactive() {
			return fmt.Errorf("no terminal to confirm on: use --auto-approve, or plat5 plan -out and plat5 apply plan.json")
		}
		if !confirmed(os.Stdin, os.Stdout) {
			fmt.Println("Not applied.")
			return nil
		}
	}

	applied, err := client.ApplyConfigContext(ctx, applyBody(cfg.Flat, p.Revision), resolveApplyOptions(opts))
	if err != nil {
		return explain(cfg, err)
	}
	fmt.Printf("\nApplied revision %d.\n", applied.Revision)
	return reportGateway(ctx, client, applied.Revision, os.Stdout, "")
}

// confirmed asks to apply. Only yes applies.
func confirmed(in io.Reader, out io.Writer) bool {
	_, _ = fmt.Fprint(out, "\nApply this plan? Only yes applies: ")
	line, _ := bufio.NewReader(in).ReadString('\n')
	return strings.TrimSpace(line) == "yes"
}

// How long an apply waits for the gateway's replicas to report the new
// revision, and how often it asks.
var (
	gatewayWait = 10 * time.Second
	gatewayPoll = 500 * time.Millisecond
)

// reportGateway waits for every gateway and identity replica to load revision or
// refuse it, up to gatewayWait, then prints where they stand. A refusal on either
// service is an error: the revision is applied, and that replica keeps serving
// the revision it had.
func reportGateway(ctx context.Context, client *controlplane.Client, revision int64, w io.Writer, indent string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	deadline := time.Now().Add(gatewayWait)
	var st *controlplane.Status
	for {
		var err error
		st, err = client.Status()
		if err != nil {
			return err
		}
		if (gatewaySettled(st.Gateway, revision) && gatewaySettled(st.Identity, revision)) || !time.Now().Before(deadline) {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(gatewayPoll):
		}
	}
	gwErr := reportReader(w, indent, "gateway", st.Gateway, revision)
	idErr := reportReader(w, indent, "identity", st.Identity, revision)
	if gwErr != nil {
		return gwErr
	}
	return idErr
}

func reportReader(w io.Writer, indent, name string, replicas []controlplane.GatewayReplica, revision int64) error {
	if len(replicas) == 0 {
		_, _ = fmt.Fprintf(w, "%s%s: no replica has reported in the last minute\n", indent, name)
		return nil
	}
	on, refused := 0, 0
	for _, r := range replicas {
		if r.Loaded >= revision {
			on++
		}
	}
	_, _ = fmt.Fprintf(w, "%s%s: %d/%d replicas on revision %d\n", indent, name, on, len(replicas), revision)
	for _, r := range replicas {
		switch {
		case r.Loaded >= revision:
		case r.Refused != nil && r.Refused.Revision >= revision:
			refused++
			_, _ = fmt.Fprintf(w, "%s  %s refused revision %d: %s\n", indent, r.Replica, r.Refused.Revision, r.Refused.Reason)
		default:
			_, _ = fmt.Fprintf(w, "%s  %s is still on revision %d\n", indent, r.Replica, r.Loaded)
		}
	}
	if refused > 0 {
		return fmt.Errorf("revision %d is applied, but %d of %d %s replicas refused it and serve the revision they had", revision, refused, len(replicas), name)
	}
	return nil
}

// gatewaySettled reports whether every replica has loaded revision or refused it.
func gatewaySettled(replicas []controlplane.GatewayReplica, revision int64) bool {
	if len(replicas) == 0 {
		return false
	}
	for _, r := range replicas {
		if r.Loaded < revision && (r.Refused == nil || r.Refused.Revision < revision) {
			return false
		}
	}
	return true
}
