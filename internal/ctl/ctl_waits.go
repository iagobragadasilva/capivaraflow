package ctl

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

// wait is a paused step of a run, as the API lists it.
type wait struct {
	ID          string         `json:"id"`
	ExecutionID string         `json:"executionId"`
	WorkflowID  string         `json:"workflowId"`
	NodeName    string         `json:"nodeName"`
	Kind        string         `json:"kind"`
	Info        map[string]any `json:"info"`
	CreatedAt   time.Time      `json:"createdAt"`
	Deadline    *time.Time     `json:"deadline"`
}

func waitsCmd() *cobra.Command {
	var output, execution string
	cmd := &cobra.Command{
		Use:     "waits",
		Aliases: []string{"wait", "approvals"},
		Short:   "List paused runs (approvals, waits for a call or a date); approve, reject or resume them",
		Long: `Runs pause at "Ask for approval" and "Wait" steps. Approvals are answered on
the run's approval page ({{ $execution.approvalUrl }}) or here; a wait for a
call is resumed by its address ({{ $execution.resumeUrl }}) or here, and a
timed wait can be ended early with resume.`,
		Example: `  capi workflow execution waits
  capi workflow execution waits approve 0193b1... -m "ok, go ahead"
  capi workflow execution waits reject 0193b1... -m "too expensive"
  capi workflow execution waits resume 0193b1... --data code=123`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			path := "/waits"
			if execution != "" {
				path += "?execution=" + url.QueryEscape(execution)
			}
			var list []wait
			if err := c.Do(cmd.Context(), "GET", c.ws(path), nil, &list); err != nil {
				return err
			}
			return render(output, list, func(t *table) {
				t.head("ID", "KIND", "STEP", "EXECUTION", "SINCE", "ASKS")
				for _, w := range list {
					asks := "-"
					if m, ok := w.Info["message"].(string); ok && m != "" {
						asks = strings.ReplaceAll(m, "\n", " ")
						if len(asks) > 60 {
							asks = asks[:60] + "…"
						}
					}
					t.row(w.ID, w.Kind, w.NodeName, w.ExecutionID, w.CreatedAt.Local().Format("2006-01-02 15:04"), asks)
				}
			})
		},
	}
	outputFlag(cmd, &output)
	cmd.Flags().StringVar(&execution, "execution", "", "only the waits of this execution")
	cmd.AddCommand(waitAnswerCmd("approve"), waitAnswerCmd("reject"), waitAnswerCmd("resume"))
	return cmd
}

func waitAnswerCmd(verb string) *cobra.Command {
	var comment string
	var data []string
	short := map[string]string{
		"approve": "Approve an \"Ask for approval\" step",
		"reject":  "Reject an \"Ask for approval\" step",
		"resume":  "Resume a wait for a call (with --data KEY=VALUE) or end a timed wait now",
	}[verb]
	cmd := &cobra.Command{
		Use:   verb + " ID",
		Short: short,
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			body := map[string]any{}
			switch verb {
			case "approve":
				body["decision"], body["comment"] = "approved", comment
			case "reject":
				body["decision"], body["comment"] = "rejected", comment
			default:
				d := map[string]any{}
				for _, kv := range data {
					k, v, ok := strings.Cut(kv, "=")
					if !ok {
						return fmt.Errorf("%q: use --data KEY=VALUE", kv)
					}
					d[k] = v
				}
				body["data"] = d
			}
			if err := c.Do(cmd.Context(), "POST", c.ws("/waits/"+url.PathEscape(args[0])), body, nil); err != nil {
				var ae *APIError
				if errors.As(err, &ae) && (ae.Status == 404 || ae.Status == 409) {
					return errors.New("no step with this id is waiting (it may have been answered, timed out or stopped)")
				}
				return err
			}
			fmt.Println("Sent.")
			return nil
		},
	}
	if verb == "resume" {
		cmd.Flags().StringArrayVar(&data, "data", nil, "KEY=VALUE given to the step (repeat)")
	} else {
		cmd.Flags().StringVarP(&comment, "message", "m", "", "written answer")
	}
	return cmd
}
