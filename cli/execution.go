package cli

import (
	"encoding/json/v2"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/absmach/propeller/pkg/api/operations"
	"github.com/absmach/propeller/pkg/execution"
	"github.com/absmach/propeller/pkg/sdk"
	"github.com/google/uuid"
	"github.com/spf13/cobra"
)

type executionArgs struct {
	tokenFile, from, until, status string
	after                          int64
	filter                         operations.Filter
}

func NewExecutionCmd() *cobra.Command {
	var a executionArgs
	root := &cobra.Command{Use: "execution", Short: "Administer private durable execution with an Atom bearer file"}
	root.PersistentFlags().StringVar(&a.tokenFile, "token-file", "", "Private file containing an Atom tenant bearer")
	command := func(use, short string, n int) *cobra.Command {
		cmd := &cobra.Command{Use: use, Short: short, Args: cobra.ExactArgs(n), RunE: a.run}
		root.AddCommand(cmd)

		return cmd
	}
	command("register <snapshot-file> <generation>", "Stage a reviewed function and trigger revision", 2)
	command("activate <trigger> <generation> <revision>", "Activate or roll back a revision", 3)
	command("status <trigger>", "Inspect registry and upstream status", 1)
	command("version <trigger> <function-version>", "Check registration and verification", 2)
	command("pause <trigger> <generation>", "Pause all revisions of the trigger", 2)
	command("resume <trigger> <generation>", "Recheck and resume the paused trigger", 2)
	command("retry <run> <generation>", "Reopen a known failure with its original identities", 2)
	command("cancel <run> <generation>", "Fence pending work without undoing external actions", 2)
	command("metrics", "Show tenant execution metrics", 0)
	list := command("runs", "List authorized runs, newest first", 0)
	list.Flags().StringVar(&a.filter.Trigger, "trigger", "", "Trigger ID")
	list.Flags().StringVar(&a.filter.Cursor, "cursor", "", "Opaque next page token")
	list.Flags().StringVar(&a.status, "status", "", "Run status")
	list.Flags().StringVar(&a.from, "from", "", "Inclusive RFC3339 timestamp")
	list.Flags().StringVar(&a.until, "until", "", "Exclusive RFC3339 timestamp")
	detail := command("run <id>", "Inspect a run and its attempts", 1)
	detail.Flags().Int64Var(&a.after, "after", 0, "Return attempts after this generation")
	for _, cmd := range []*cobra.Command{list, detail} {
		cmd.Flags().IntVar(&a.filter.Limit, "limit", 25, "Page size (1-63)")
	}

	return root
}

func executionFile(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, sdk.ErrExecutionRequest
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || int64(len(data)) > limit {
		return nil, sdk.ErrExecutionRequest
	}

	return data, nil
}

func (a *executionArgs) run(cmd *cobra.Command, args []string) error {
	origin, err := cmd.Flags().GetString("manager-url")
	if err != nil {
		return err
	}
	token, err := executionFile(a.tokenFile, 8194)
	if err != nil {
		return fmt.Errorf("read --token-file: %w", err)
	}
	client, err := sdk.NewExecutionClient(origin, strings.TrimSuffix(strings.TrimSuffix(string(token), "\n"), "\r"))
	if err != nil {
		return err
	}
	result, err := a.invoke(cmd, args, client)
	if err != nil {
		return err
	}
	if metrics, ok := result.(string); ok {
		_, err = fmt.Fprint(cmd.OutOrStdout(), metrics)

		return err
	}
	b, err := json.Marshal(result)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(cmd.OutOrStdout(), string(b))

	return err
}

func (a *executionArgs) invoke(cmd *cobra.Command, args []string, c *sdk.ExecutionClient) (any, error) {
	ctx := cmd.Context()
	switch cmd.Name() {
	case "status":
		return c.TriggerStatus(ctx, args[0])
	case "version":
		return c.Version(ctx, args[0], args[1])
	case "metrics":
		return c.Metrics(ctx)
	case "runs":
		f := a.filter
		f.Status = execution.RunState(a.status)
		for _, dst := range []struct {
			text string
			t    *time.Time
		}{{a.from, &f.From}, {a.until, &f.Until}} {
			if dst.text != "" {
				parsed, err := time.Parse(time.RFC3339Nano, dst.text)
				if err != nil || parsed.IsZero() {
					return nil, sdk.ErrExecutionRequest
				}
				*dst.t = parsed
			}
		}
		if f.Limit < 1 {
			return nil, sdk.ErrExecutionRequest
		}

		return c.ListRuns(ctx, f)
	case "run":
		id, err := uuid.Parse(args[0])
		if err != nil || a.filter.Limit < 1 {
			return nil, sdk.ErrExecutionRequest
		}

		return c.GetRun(ctx, id, a.after, a.filter.Limit)
	}
	generation, err := strconv.ParseInt(args[1], 10, 64)
	if err != nil || generation < 0 {
		return nil, sdk.ErrExecutionRequest
	}
	switch cmd.Name() {
	case "register":
		data, err := executionFile(args[0], execution.MaxSnapshotBytes)
		if err != nil {
			return nil, err
		}
		snapshot, err := execution.DecodeSnapshot(data)
		if err != nil {
			return nil, sdk.ErrExecutionRequest
		}

		return c.Register(ctx, snapshot, generation)
	case "activate":
		revision, err := strconv.ParseInt(args[2], 10, 64)
		if err != nil {
			return nil, sdk.ErrExecutionRequest
		}

		return c.Activate(ctx, args[0], generation, revision)
	case "pause":
		return c.Pause(ctx, args[0], generation)
	case "resume":
		return c.Resume(ctx, args[0], generation)
	case "retry", "cancel":
		id, err := uuid.Parse(args[0])
		if err != nil {
			return nil, sdk.ErrExecutionRequest
		}
		if cmd.Name() == "retry" {
			return c.Retry(ctx, id, generation)
		}

		return c.Cancel(ctx, id, generation)
	default:
		return nil, sdk.ErrExecutionRequest
	}
}
