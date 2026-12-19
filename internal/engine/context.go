package engine

import (
	"capivaraflow/internal/netguard"
	"capivaraflow/internal/userdata"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"time"

	"capivaraflow/internal/container"
	"capivaraflow/internal/docker"
	"capivaraflow/internal/domain"
	"capivaraflow/internal/nodes"
	"capivaraflow/internal/script"
)

// nodeContext implements nodes.Context for one node execution.
type nodeContext struct {
	ctx     context.Context
	eng     *Engine
	ex      *domain.Execution
	node    domain.Node
	desc    nodes.Descriptor
	in      map[string][]domain.Item
	outputs map[string][]domain.Item
	logs    *logBuffer
	branch  *[]domain.NodeRun // runs of the loop body this step ran
}

func (c *nodeContext) Ctx() context.Context             { return c.ctx }
func (c *nodeContext) Node() domain.Node                { return c.node }
func (c *nodeContext) WorkspaceID() string              { return c.ex.WorkspaceID }
func (c *nodeContext) ExecutionID() string              { return c.ex.ID }
func (c *nodeContext) Check() bool                      { return c.ex.Check }
func (c *nodeContext) TriggerData() map[string]any      { return c.ex.TriggerData }
func (c *nodeContext) Inputs() map[string][]domain.Item { return c.in }
func (c *nodeContext) LLM() nodes.LLM                   { return c.eng.llm }

func (c *nodeContext) Input() []domain.Item {
	if items, ok := c.in["main"]; ok {
		return items
	}
	var all []domain.Item
	for _, items := range c.in {
		all = append(all, items...)
	}
	return all
}

func (c *nodeContext) env(item int) *script.Env {
	in := c.Input()
	var cur map[string]any
	if item >= 0 && item < len(in) {
		cur = in[item]
	}
	nodesOut := make(map[string][]map[string]any, len(c.outputs))
	for k, v := range c.outputs {
		nodesOut[k] = v
	}
	return &script.Env{
		JSON: cur, Items: in, ItemIndex: item, Nodes: nodesOut, EnvVars: c.eng.opts.EnvVars,
		Execution: c.executionVars(),
		Workflow:  map[string]any{"id": c.ex.WorkflowID},
	}
}

func (c *nodeContext) spec(name string) *nodes.ParamSpec {
	for i := range c.desc.Params {
		if c.desc.Params[i].Name == name {
			return &c.desc.Params[i]
		}
	}
	return nil
}

func (c *nodeContext) Raw(name string) any {
	if v, ok := c.node.Params[name]; ok {
		if s := c.spec(name); s != nil && s.Type == nodes.TKeyValue {
			return nodes.KeyValueList(v) // saved as an object by older versions or the API
		}
		return v
	}
	if s := c.spec(name); s != nil {
		return s.Default
	}
	return nil
}

func (c *nodeContext) Param(name string, item int) (any, error) {
	v := c.Raw(name)
	if s := c.spec(name); s != nil && s.NoExpr {
		return v, nil
	}
	return c.resolve(v, item)
}

// resolve evaluates templates recursively inside strings, maps and lists.
func (c *nodeContext) resolve(v any, item int) (any, error) {
	switch x := v.(type) {
	case string:
		if !script.HasExpression(x) {
			return x, nil
		}
		return c.eng.js.Template(c.ctx, x, c.env(item))
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			r, err := c.resolve(val, item)
			if err != nil {
				return nil, err
			}
			out[k] = r
		}
		return out, nil
	case []any:
		out := make([]any, len(x))
		for i, val := range x {
			r, err := c.resolve(val, item)
			if err != nil {
				return nil, err
			}
			out[i] = r
		}
		return out, nil
	}
	return v, nil
}

func (c *nodeContext) String(name string, item int) (string, error) {
	v, err := c.Param(name, item)
	if err != nil {
		return "", err
	}
	return script.Stringify(v), nil
}

func (c *nodeContext) Number(name string, item int) (float64, error) {
	v, err := c.Param(name, item)
	if err != nil {
		return 0, err
	}
	switch x := v.(type) {
	case float64:
		return x, nil
	case int64:
		return float64(x), nil
	case int:
		return float64(x), nil
	case string:
		if x == "" {
			return 0, nil
		}
		f, err := strconv.ParseFloat(x, 64)
		if err != nil {
			return 0, fmt.Errorf("parameter %s: %q is not a number", name, x)
		}
		return f, nil
	case nil:
		return 0, nil
	}
	return 0, fmt.Errorf("parameter %s is not a number", name)
}

func (c *nodeContext) Bool(name string, item int) (bool, error) {
	v, err := c.Param(name, item)
	if err != nil {
		return false, err
	}
	return nodes.Truthy(v), nil
}

func (c *nodeContext) Eval(expr string, item int) (any, error) {
	return c.eng.js.Eval(c.ctx, expr, c.env(item))
}

func (c *nodeContext) Template(s string, item int) (any, error) {
	return c.eng.js.Template(c.ctx, s, c.env(item))
}

func (c *nodeContext) RunCode(code string, item int, all bool) (any, error) {
	// In "all" mode $json is the first item, as people and models expect
	// when a step gets one item; the whole input is in items.
	env := c.env(item)
	return c.eng.js.RunCode(c.ctx, code, env, func(s string) {
		c.Log("%s", s)
	})
}

func (c *nodeContext) RunLanguage(lang, code string, item int, all bool) (any, error) {
	env := c.env(item)
	req := script.PythonRequest{Code: code, Items: env.Items, ItemIndex: item, Nodes: env.Nodes, Vars: env.Vars,
		Env: env.EnvVars, Execution: env.Execution, Workflow: env.Workflow}
	if !all {
		req.Item = env.JSON
	}
	rt, ok := c.eng.opts.Runtimes[lang]
	if !ok {
		return nil, fmt.Errorf("unknown code language %q (available: javascript, %s)", lang, strings.Join(script.RuntimeIDs(c.eng.opts.Runtimes), ", "))
	}
	var runner *script.ContainerRunner
	if c.eng.opts.Containers != nil {
		runner = &script.ContainerRunner{Engine: c.eng.opts.Containers, Timeout: c.eng.opts.CodeTimeout}
	}
	labels := map[string]string{container.LabelManaged: "true", container.LabelWorkspace: c.ex.WorkspaceID, container.LabelWorkflow: c.ex.WorkflowID, container.LabelRole: "code"}
	return runner.Run(c.ctx, rt, code, req, labels, func(s string) { c.Log("%s", s) })
}

func (c *nodeContext) Credential() (string, map[string]any, error) {
	if c.node.Credential == "" {
		return "", nil, nil
	}
	cred, err := c.eng.store.Credential(c.ctx, c.ex.WorkspaceID, c.node.Credential)
	if err != nil {
		return "", nil, fmt.Errorf("credential %s not found", c.node.Credential)
	}
	if len(c.desc.Credentials) > 0 {
		allowed := false
		for _, t := range c.desc.Credentials {
			if t == cred.Type {
				allowed = true
			}
		}
		if !allowed {
			return "", nil, fmt.Errorf("credential %q has type %s, but this node accepts %v", cred.Name, cred.Type, c.desc.Credentials)
		}
	}
	data := map[string]any{}
	if err := c.eng.vault.DecryptJSON(c.ctx, cred.WorkspaceID, cred.Data, &data); err != nil {
		return "", nil, fmt.Errorf("decrypt credential: %w", err)
	}
	if c.eng.resolve != nil {
		if data, err = c.eng.resolve(c.ctx, cred, data); err != nil {
			return "", nil, err
		}
	}
	return cred.Type, data, nil
}

func (c *nodeContext) Log(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	c.logs.add(msg)
	c.eng.log.Debug(msg, slog.String("node", c.node.Name), slog.String("execution", c.ex.ID))
}

// Audit records an action a node performed (an infrastructure change, …)
// in the audit trail of the workflow's project.
func (c *nodeContext) Audit(action, target string, details map[string]any) {
	if details == nil {
		details = map[string]any{}
	}
	details["node"] = c.node.Name
	details["mode"] = string(c.ex.Mode)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.eng.store.Audit(ctx, domain.AuditEvent{WorkspaceID: c.ex.WorkspaceID, WorkflowID: c.ex.WorkflowID,
		ExecutionID: c.ex.ID, UserID: c.ex.CreatedBy, Actor: domain.ActorWorkflow, Action: action, Target: target,
		TargetName: target, Details: details}); err != nil {
		c.eng.log.Warn("audit failed", "error", err)
	}
	c.logs.add(fmt.Sprintf("%s %s", action, target))
}

func (c *nodeContext) CallWorkflow(workflowID string, items []domain.Item) ([]domain.Item, error) {
	return c.eng.callWorkflow(c.ctx, c.ex, workflowID, items)
}

func (c *nodeContext) Containers() (container.Engine, error) {
	if c.eng.opts.Containers == nil {
		return nil, errors.New("containers are unavailable on this server (see the server log; container_engine may be off, or the kernel lacks user namespaces)")
	}
	return c.eng.opts.Containers, nil
}

func (c *nodeContext) Volumes(names []string) (map[string]string, error) {
	return c.eng.store.EnsureVolumes(c.ctx, c.ex.WorkspaceID, names)
}

func (c *nodeContext) Images() (nodes.Images, error) {
	if c.eng.opts.Images == nil {
		return nil, errors.New("building images needs containers, which are unavailable on this server (see the server log)")
	}
	return c.eng.opts.Images, nil
}

func (c *nodeContext) Infra() (nodes.Infra, error) {
	if c.eng.opts.Infra == nil {
		return nil, errors.New("infrastructure is unavailable on this server")
	}
	return c.eng.opts.Infra, nil
}

func (c *nodeContext) Services() (nodes.Services, error) {
	if c.eng.opts.Services == nil {
		return nil, errors.New("services need containers, which are unavailable on this server (see the server log)")
	}
	return c.eng.opts.Services, nil
}

func (c *nodeContext) Jobs() (nodes.Jobs, error) {
	if c.eng.opts.Jobs == nil {
		return nil, errors.New("jobs need containers, which are unavailable on this server (see the server log)")
	}
	return c.eng.opts.Jobs, nil
}

// ProjectID is the project of the running workflow ("" when unknown).
func (c *nodeContext) ProjectID() string {
	if c.ex.WorkflowID == "" {
		return ""
	}
	wf, err := c.eng.store.Workflow(c.ctx, c.ex.WorkspaceID, c.ex.WorkflowID)
	if err != nil {
		return ""
	}
	return wf.ProjectID
}

// Docker connects to the daemon named by the step's Docker connection (type
// dockerHost). Without one it uses the local socket, which works only when
// the operating system lets the capi local user reach it: access is granted by
// the connection or by the host, not by an capivaraflow switch.
func (c *nodeContext) Docker() (*docker.Client, error) {
	host := ""
	if typ, data, err := c.Credential(); err != nil {
		return nil, err
	} else if typ == "dockerHost" {
		host, _ = data["host"].(string)
	}
	cli, err := docker.NewGuarded(host)
	if err != nil {
		return nil, fmt.Errorf("docker connection: %w", err)
	}
	return cli, nil
}

func (c *nodeContext) WorkflowID() string { return c.ex.WorkflowID }

// Dial reaches an application of the workspace by its name, through the
// orchestrator (the server itself is not in the containers' network, where
// that name resolves), and any other host directly through the outbound
// guard (internal/netguard): loopback, metadata and private addresses are
// refused unless the server configuration opens them.
func (c *nodeContext) Dial(ctx context.Context, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	if d, ok := c.eng.opts.Services.(interface {
		DialService(ctx context.Context, workspaceID, name string, port int) (net.Conn, error)
	}); ok && appName(host) {
		if _, err := c.eng.opts.Services.Get(ctx, c.ex.WorkspaceID, host); err == nil {
			n, err := strconv.Atoi(port)
			if err != nil {
				return nil, fmt.Errorf("port %q of %s is not a number", port, host)
			}
			return d.DialService(ctx, c.ex.WorkspaceID, host, n)
		}
	}
	return netguard.DialTimeout(15*time.Second)(ctx, "tcp", addr)
}

// appName reports whether host could be an application's name: a single
// label that is not an address of this machine.
func appName(host string) bool {
	return host != "" && host != "localhost" && !strings.Contains(host, ".") && net.ParseIP(host) == nil
}

func (c *nodeContext) Tables() (*userdata.Store, error) {
	if c.eng.opts.UserData == nil {
		return nil, errors.New("tables are not available on this server")
	}
	return c.eng.opts.UserData, nil
}
