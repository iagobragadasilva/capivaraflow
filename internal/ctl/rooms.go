package ctl

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"capivaraflow/internal/domain"
)

// capi room: agent rooms, where people and several AI agents discuss.
// Kept small: list, show, create, say and log; agents, tasks and decisions
// are managed in the panel or through the API (capi api rooms).

type roomListItem struct {
	domain.Room
	WorkflowName string   `json:"workflowName,omitempty"`
	Agents       []string `json:"agents"`
	Busy         bool     `json:"busy"`
}

type roomView struct {
	Room         domain.Room              `json:"room"`
	Participants []domain.RoomParticipant `json:"participants"`
	Tasks        []domain.RoomTask        `json:"tasks"`
	Decisions    []domain.RoomMessage     `json:"decisions"`
	Busy         bool                     `json:"busy"`
	CanManage    bool                     `json:"canManage"`
}

func roomsCmd() *cobra.Command {
	var output, workflow string
	cmd := &cobra.Command{
		Use:     "rooms",
		Aliases: []string{"room"},
		Short:   "Agent rooms: discussions of people and several AI agents (list, show, create, say, log)",
		Long: `A room is a discussion of the workspace's people and several AI agents, each
with a name, a model and an instruction. Writing "@Name" calls that agent,
"@all" every agent; a message without @ calls every agent once (or nobody,
as the room says). In a workspace room agents only talk; in a workflow's room
(--workflow) they work on that workflow when asked, and every change waits for
an approval.`,
		Example: `  capi room
  capi room create Product --agent Astrinha=Claude --agent Claudinho=Local:qwen3
  capi room say Product "How do we simplify the WhatsApp flow?"
  capi room say Product "@Claudinho what can go wrong with that?"
  capi room log Product --last 10
  capi room --workflow Orders
  capi room create --workflow Orders --agent Helper=Claude`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			path := c.ws("/rooms")
			if workflow != "" {
				wf, err := c.findWorkflow(cmd.Context(), workflow)
				if err != nil {
					return err
				}
				path += "?workflow=" + url.QueryEscape(wf.ID)
			}
			var list []roomListItem
			if err := c.Do(cmd.Context(), "GET", path, nil, &list); err != nil {
				return err
			}
			return render(output, list, func(t *table) {
				t.head("NAME", "WORKFLOW", "AGENTS", "ANSWERING", "CHANGED")
				for _, r := range list {
					t.row(r.Name, dash(r.WorkflowName), dash(strings.Join(r.Agents, ", ")), yesNo(r.Busy), ago(r.UpdatedAt))
				}
			})
		},
	}
	outputFlag(cmd, &output)
	cmd.Flags().StringVar(&workflow, "workflow", "", "only the room of this workflow (name or id)")
	cmd.AddCommand(roomShowCmd(), roomCreateCmd(), roomSayCmd(), roomLogCmd())
	return cmd
}

// findRoom finds a room by id or name.
func (c *Client) findRoom(ctx context.Context, ref string) (roomListItem, error) {
	var list []roomListItem
	if err := c.Do(ctx, "GET", c.ws("/rooms"), nil, &list); err != nil {
		return roomListItem{}, err
	}
	var hits []roomListItem
	for _, r := range list {
		if r.ID == ref {
			return r, nil
		}
		if strings.EqualFold(r.Name, ref) {
			hits = append(hits, r)
		}
	}
	switch len(hits) {
	case 1:
		return hits[0], nil
	case 0:
		return roomListItem{}, fmt.Errorf("no room named %q (see: capi room)", ref)
	}
	return roomListItem{}, fmt.Errorf("%d rooms are named %q; use the id", len(hits), ref)
}

func roomShowCmd() *cobra.Command {
	var output string
	cmd := &cobra.Command{
		Use:   "show ROOM",
		Short: "Show a room: its agents, decisions and tasks",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			r, err := c.findRoom(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			var v roomView
			if err := c.Do(cmd.Context(), "GET", c.ws("/rooms/"+r.ID), nil, &v); err != nil {
				return err
			}
			if output != "" && output != "table" {
				return render(output, v, nil)
			}
			fmt.Printf("%s (without @: %s)\n\nAgents:\n", v.Room.Name, v.Room.PlainCalls)
			names := map[string]string{}
			t := newTable()
			t.head("NAME", "PROVIDER", "MODEL", "INSTRUCTION")
			for _, p := range v.Participants {
				names[p.ID] = p.Name
				t.row("@"+p.Name, p.ProviderID, dash(p.Model), dash(oneLine(p.Instruction, 60)))
			}
			t.flush()
			if len(v.Decisions) > 0 {
				fmt.Println("\nDecisions:")
				for _, d := range v.Decisions {
					fmt.Printf("  - [%s] %s\n", d.AuthorName, oneLine(d.Text, 100))
				}
			}
			if len(v.Tasks) > 0 {
				fmt.Println("\nTasks:")
				for _, tk := range v.Tasks {
					fmt.Printf("  - %s, %s: %s\n", names[tk.AssigneeID], tk.State, oneLine(tk.Scope, 80))
				}
			}
			if v.Busy {
				fmt.Println("\n(the agents are answering)")
			}
			return nil
		},
	}
	outputFlag(cmd, &output)
	return cmd
}

func roomCreateCmd() *cobra.Command {
	var agents []string
	var plain, workflow string
	cmd := &cobra.Command{
		Use:   "create NAME | create --workflow WORKFLOW",
		Short: "Create a room with its agents (--agent Name=Provider[:model])",
		Example: `  capi room create Product --agent Astrinha=Claude --agent Claudinho=Local:qwen3
  capi room create Team --agent Helper=Claude --without-at nobody
  capi room create --workflow Orders --agent Helper=Claude`,
		Args: func(cmd *cobra.Command, args []string) error {
			if workflow != "" {
				return cobra.MaximumNArgs(1)(cmd, args)
			}
			return cobra.ExactArgs(1)(cmd, args)
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			var ps []map[string]any
			for _, a := range agents {
				name, spec, ok := strings.Cut(a, "=")
				if !ok || name == "" || spec == "" {
					return fmt.Errorf("--agent %q: write it as Name=Provider or Name=Provider:model", a)
				}
				provider, model, _ := strings.Cut(spec, ":")
				p, err := c.findProvider(cmd, provider)
				if err != nil {
					return err
				}
				ps = append(ps, map[string]any{"name": name, "providerId": p.ID, "model": model})
			}
			body := map[string]any{"plainCalls": plain, "participants": ps}
			if len(args) > 0 {
				body["name"] = args[0]
			}
			if workflow != "" {
				wf, err := c.findWorkflow(cmd.Context(), workflow)
				if err != nil {
					return err
				}
				body["workflowId"] = wf.ID
			}
			var out struct {
				Room domain.Room `json:"room"`
			}
			if err := c.Do(cmd.Context(), "POST", c.ws("/rooms"), body, &out); err != nil {
				return err
			}
			if workflow != "" {
				fmt.Printf("The room of the workflow is %s (%s).\n", out.Room.Name, out.Room.ID)
			} else {
				fmt.Printf("Created room %s (%s).\n", out.Room.Name, out.Room.ID)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&workflow, "workflow", "", "open the workflow's own room (made the first time; agents are added only then)")
	cmd.Flags().StringArrayVar(&agents, "agent", nil, "an agent: Name=Provider or Name=Provider:model (repeat it)")
	cmd.Flags().StringVar(&plain, "without-at", "everyone", "who answers a message without @: everyone or nobody")
	return cmd
}

func roomSayCmd() *cobra.Command {
	var replyTo string
	var accept, noWait bool
	var timeout time.Duration
	cmd := &cobra.Command{
		Use:   "say ROOM MESSAGE",
		Short: "Write in a room and print the agents' answers",
		Long: `Writes a message in the room and waits for the answers it called for.
The first time the room's content would go to an AI provider, the server
asks to confirm it: add --accept-providers once you agree.`,
		Example: `  capi room say Product "How do we simplify the WhatsApp flow?" --accept-providers
  capi room say Product "@Claudinho criticize Astrinha's idea"`,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			r, err := c.findRoom(ctx, args[0])
			if err != nil {
				return err
			}
			var out struct {
				Message domain.RoomMessage   `json:"message"`
				Answers []domain.RoomMessage `json:"answers"`
			}
			body := map[string]any{"text": args[1], "replyTo": replyTo, "acknowledge": accept}
			if err := c.Do(ctx, "POST", c.ws("/rooms/"+r.ID+"/messages"), body, &out); err != nil {
				if strings.Contains(err.Error(), "confirm that the room's content") {
					return fmt.Errorf("%w\nrun it again with --accept-providers to agree", err)
				}
				return err
			}
			if len(out.Answers) == 0 {
				fmt.Println("Sent. No agent was called.")
				return nil
			}
			if noWait {
				fmt.Println("Sent. Read the answers with: capi room log", strconvQuote(r.Name))
				return nil
			}
			waiting := map[string]bool{}
			for _, a := range out.Answers {
				waiting[a.ID] = true
			}
			deadline := time.Now().Add(timeout)
			for len(waiting) > 0 {
				time.Sleep(time.Second)
				var page struct {
					Messages []domain.RoomMessage `json:"messages"`
				}
				if err := c.Do(ctx, "GET", c.ws("/rooms/"+r.ID+"/messages?limit=100"), nil, &page); err != nil {
					return err
				}
				for _, m := range page.Messages {
					if waiting[m.ID] && m.State != domain.RoomThinking {
						delete(waiting, m.ID)
						printRoomMessage(m)
					}
				}
				if time.Now().After(deadline) {
					return fmt.Errorf("the agents are still answering after %s; follow with: capi room log %s", timeout, strconvQuote(r.Name))
				}
				if ctx.Err() != nil {
					return ctx.Err()
				}
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&replyTo, "reply-to", "", "id of the message this one answers (an agent's: only that agent answers)")
	cmd.Flags().BoolVar(&accept, "accept-providers", false, "agree that the room's content goes to the AI providers it calls")
	cmd.Flags().BoolVar(&noWait, "no-wait", false, "send and return at once")
	cmd.Flags().DurationVar(&timeout, "timeout", 10*time.Minute, "how long to wait for the answers")
	return cmd
}

func roomLogCmd() *cobra.Command {
	var output string
	var last int
	cmd := &cobra.Command{
		Use:   "log ROOM",
		Short: "Print a room's latest messages, with their authors and states",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			r, err := c.findRoom(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			if last <= 0 || last > 500 {
				last = 500
			}
			var page struct {
				Messages []domain.RoomMessage `json:"messages"`
			}
			if err := c.Do(cmd.Context(), "GET", c.ws(fmt.Sprintf("/rooms/%s/messages?limit=%d", r.ID, last)), nil, &page); err != nil {
				return err
			}
			if output != "" && output != "table" {
				return render(output, page.Messages, nil)
			}
			for _, m := range page.Messages {
				printRoomMessage(m)
			}
			return nil
		},
	}
	outputFlag(cmd, &output)
	cmd.Flags().IntVar(&last, "last", 30, "how many of the last messages")
	return cmd
}

func printRoomMessage(m domain.RoomMessage) {
	who := m.AuthorName
	if m.AuthorKind == domain.RoomAuthorAgent {
		who = "@" + m.AuthorName
		if m.Model != "" {
			who += " (" + m.Model + ")"
		}
		if m.State != domain.RoomAnswered {
			who += " [" + m.State + "]"
		}
	}
	if m.Decision {
		who += " [decision]"
	}
	fmt.Printf("%s  %s  %s\n", m.CreatedAt.Local().Format("15:04"), who, m.ID)
	text := m.Text
	if m.Error != "" {
		text = strings.TrimSpace(text + "\n(" + m.Error + ")")
	}
	if text != "" {
		fmt.Println(indent(text))
	}
	fmt.Println()
}

func indent(s string) string { return "  " + strings.ReplaceAll(s, "\n", "\n  ") }

func oneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}
