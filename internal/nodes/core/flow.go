package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"capivaraflow/internal/domain"
	"capivaraflow/internal/nodes"
	"capivaraflow/internal/script"
)

// flow are the steps that steer a run: loops, deliberate failures, answers
// to the HTTP request that started the run, pauses and approvals, and the
// trigger of error workflows.
func flow() []nodes.Node {
	return []nodes.Node{loopNode(), stopNode(), respondNode(), waitNode(), approvalNode(), errorTrigger()}
}

// flowOf gives the engine's run controls to a step.
func flowOf(c nodes.Context) (nodes.Flow, error) {
	f, ok := c.(nodes.Flow)
	if !ok {
		return nil, errors.New("this step needs the workflow engine")
	}
	return f, nil
}

const maxLoopBatches = 10000

func loopNode() nodes.Node {
	return define(nodes.Descriptor{
		Type: "core.loop", DisplayName: "Loop in batches", Category: "logic", Icon: "repeat", Kind: nodes.KindLogic,
		Description:   "Runs the steps connected to \"batch\" once per group of N items, then continues from \"done\" with everything they returned.",
		Outputs:       []string{"done", "batch"},
		BranchOutputs: []string{"batch"},
		Params: []nodes.ParamSpec{
			{Name: "batchSize", Label: "Items per batch", Type: nodes.TNumber, Default: 10,
				Description: "How many items go through the batch steps at a time (1 = one by one)."},
			{Name: "doneWith", Label: "\"done\" receives", Type: nodes.TOptions, Default: "results", NoExpr: true, Options: []nodes.Option{
				{Value: "results", Label: "What the batch steps returned"},
				{Value: "input", Label: "The items that came in"}}},
			{Name: "pauseSeconds", Label: "Pause between batches (seconds)", Type: nodes.TNumber, Default: 0,
				Description: "Useful to respect the rate limits of an outside service."},
			{Name: "stopOnError", Label: "Stop at the first failing batch", Type: nodes.TBoolean, Default: true, NoExpr: true,
				Description: "Off: a failing batch is recorded in \"done\" as {\"error\": ...} and the loop goes on."},
		},
		AgentHints: `Processes items N at a time. Connect the body from sourcePort "batch" (the steps after it run once per batch; ` +
			`their last steps' items are collected) and continue from sourcePort "done". No cycles are needed: never connect the body back to the loop. ` +
			`A step must not be both after "batch" and after "done". Inside the body, $json is the current item of the batch and ` +
			`$node["<loop name>"] is not updated per batch. Example: {"batchSize":50,"doneWith":"results","pauseSeconds":1}.`,
	}, func(c nodes.Context) (nodes.Result, error) {
		f, err := flowOf(c)
		if err != nil {
			return nil, err
		}
		in := c.Input()
		size, _ := c.Number("batchSize", 0)
		n := int(size)
		if n < 1 {
			n = 1
		}
		if (len(in)+n-1)/n > maxLoopBatches {
			return nil, fmt.Errorf("%d items in batches of %d make more than %d batches; raise the batch size", len(in), n, maxLoopBatches)
		}
		pause, _ := c.Number("pauseSeconds", 0)
		stop, _ := c.Bool("stopOnError", 0)
		doneWith, _ := c.Raw("doneWith").(string)
		out := []domain.Item{}
		for i := 0; i < len(in); i += n {
			if i > 0 && pause > 0 {
				select {
				case <-time.After(time.Duration(math.Min(pause, 3600) * float64(time.Second))):
				case <-c.Ctx().Done():
					return nil, c.Ctx().Err()
				}
			}
			end := i + n
			if end > len(in) {
				end = len(in)
			}
			res, err := f.RunBranch("batch", in[i:end])
			if err != nil {
				if stop || c.Ctx().Err() != nil {
					return nil, fmt.Errorf("batch %d: %w", i/n+1, err)
				}
				c.Log("batch %d failed: %v", i/n+1, err)
				out = append(out, domain.Item{"error": err.Error(), "batch": i/n + 1})
				continue
			}
			out = append(out, res...)
		}
		c.Log("%d items in %d batches", len(in), (len(in)+n-1)/n)
		if doneWith == "input" {
			return nodes.Result{"done": in}, nil
		}
		return nodes.Result{"done": out}, nil
	})
}

func stopNode() nodes.Node {
	return define(nodes.Descriptor{
		Type: "core.stop", DisplayName: "Stop with error", Category: "logic", Icon: "octagon-x", Kind: nodes.KindLogic,
		Description: "Ends the run as failed, with your own message and code. The error workflow, if set, receives both.",
		Outputs:     []string{},
		Params: []nodes.ParamSpec{
			{Name: "message", Label: "Error message", Type: nodes.TString, Required: true, Multiline: true,
				Placeholder: "Order {{ $json.id }} has no customer"},
			{Name: "code", Label: "Error code", Type: nodes.TString, Placeholder: "MISSING_CUSTOMER",
				Description: "Optional. A short code an error workflow can route on."},
		},
		AgentHints: `Fails the execution on purpose, usually after a Condition. Expressions use the first item. ` +
			`Example: {"message":"Order {{ $json.id }} has no customer","code":"MISSING_CUSTOMER"}. ` +
			`The error workflow receives {"message":..., "code":...}. Has no outputs.`,
	}, func(c nodes.Context) (nodes.Result, error) {
		msg, err := c.String("message", 0)
		if err != nil {
			return nil, err
		}
		code, err := c.String("code", 0)
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(msg) == "" {
			msg = "the workflow was stopped"
		}
		return nil, &nodes.StopError{Code: strings.TrimSpace(code), Message: msg}
	})
}

func respondNode() nodes.Node {
	show := func(v ...string) map[string][]string { return map[string][]string{"respondWith": v} }
	return define(nodes.Descriptor{
		Type: "core.respond", DisplayName: "Answer the request", Category: "http", Icon: "reply", Kind: nodes.KindAction,
		Description: "Chooses the HTTP answer of the webhook that started the run: status, headers and a JSON, text or HTML body, or a redirect.",
		Params: []nodes.ParamSpec{
			{Name: "respondWith", Label: "Answer with", Type: nodes.TOptions, Default: "json", NoExpr: true, Options: []nodes.Option{
				{Value: "json", Label: "JSON"}, {Value: "text", Label: "Text"}, {Value: "html", Label: "HTML page"},
				{Value: "firstItem", Label: "The first incoming item"}, {Value: "allItems", Label: "All incoming items"},
				{Value: "redirect", Label: "Redirect to an address"}, {Value: "empty", Label: "No body"}}},
			{Name: "json", Label: "JSON body", Type: nodes.TJSON, Default: `{"ok": true}`, ShowIf: show("json"),
				Description: "May use expressions, for example {\"id\": \"{{ $json.id }}\"}."},
			{Name: "text", Label: "Body", Type: nodes.TString, Multiline: true, ShowIf: show("text", "html")},
			{Name: "redirectUrl", Label: "Redirect to", Type: nodes.TString, Placeholder: "https://example.com/thanks", ShowIf: show("redirect")},
			{Name: "status", Label: "Status code", Type: nodes.TNumber, Default: 200,
				Description: "200 by default; a redirect uses 302 unless you choose another 3xx code."},
			{Name: "headers", Label: "Headers", Type: nodes.TKeyValue},
		},
		AgentHints: `Use in workflows started by trigger.webhook whose "respond" is "respondNode". Expressions use the first item. ` +
			`The step passes its items on unchanged, so the workflow may continue after answering. ` +
			`Examples: {"respondWith":"json","json":"{\"id\": \"{{ $json.body.id }}\", \"ok\": true}","status":201}; ` +
			`{"respondWith":"redirect","redirectUrl":"https://example.com/thanks"}; {"respondWith":"text","text":"pong"}.`,
	}, func(c nodes.Context) (nodes.Result, error) {
		resp, err := buildResponse(c)
		if err != nil {
			return nil, err
		}
		in := c.Input()
		f, err := flowOf(c)
		if err != nil {
			return nil, err
		}
		if f.Respond(resp) {
			c.Log("answered with status %d", resp.Status)
		} else {
			c.Log("no request is waiting for an answer (test run, or answered already); would answer %d: %s", resp.Status, clip(string(resp.Body), 200))
		}
		return nodes.Main(in), nil
	})
}

func clip(s string, n int) string {
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

func buildResponse(c nodes.Context) (nodes.HTTPResponse, error) {
	r := nodes.HTTPResponse{Headers: map[string]string{}}
	st, _ := c.Number("status", 0)
	r.Status = int(st)
	if r.Status < 100 || r.Status > 599 {
		r.Status = 200
	}
	for _, h := range listParam(c, "headers") {
		name := strings.TrimSpace(fmt.Sprint(h["name"]))
		if name == "" || name == "<nil>" {
			continue
		}
		v, err := c.Template(fmt.Sprint(h["value"]), 0)
		if err != nil {
			return r, fmt.Errorf("header %s: %w", name, err)
		}
		r.Headers[name] = script.Stringify(v)
	}
	with, _ := c.Raw("respondWith").(string)
	setType := func(ct string) {
		if !hasHeader(r.Headers, "Content-Type") {
			r.Headers["Content-Type"] = ct
		}
	}
	in := c.Input()
	switch with {
	case "text", "html":
		s, err := c.String("text", 0)
		if err != nil {
			return r, err
		}
		r.Body = []byte(s)
		if with == "html" {
			setType("text/html; charset=utf-8")
		} else {
			setType("text/plain; charset=utf-8")
		}
	case "redirect":
		u, err := c.String("redirectUrl", 0)
		if err != nil {
			return r, err
		}
		if strings.TrimSpace(u) == "" {
			return r, errors.New("set the address to redirect to")
		}
		r.Headers["Location"] = strings.TrimSpace(u)
		if r.Status < 300 || r.Status > 399 {
			r.Status = 302
		}
	case "firstItem", "allItems":
		var v any = domain.Item{}
		if with == "allItems" {
			v = in
			if in == nil {
				v = []domain.Item{}
			}
		} else if len(in) > 0 {
			v = in[0]
		}
		b, err := json.Marshal(v)
		if err != nil {
			return r, err
		}
		r.Body = b
		setType("application/json")
	case "empty":
		if r.Status == 200 {
			r.Status = 204
		}
	default: // json
		v, err := c.Param("json", 0)
		if err != nil {
			return r, err
		}
		if s, ok := v.(string); ok {
			var parsed any
			if err := json.Unmarshal([]byte(s), &parsed); err != nil {
				return r, fmt.Errorf("the JSON body is not valid JSON: %v", err)
			}
			v = parsed
		}
		b, err := json.Marshal(v)
		if err != nil {
			return r, err
		}
		r.Body = b
		setType("application/json")
	}
	return r, nil
}

func hasHeader(h map[string]string, name string) bool {
	for k := range h {
		if strings.EqualFold(k, name) {
			return true
		}
	}
	return false
}

// maxWait bounds every pause: a paused run holds memory until it ends.
const maxWait = 30 * 24 * time.Hour

func unitDuration(amount float64, unit string) time.Duration {
	mult := time.Second
	switch unit {
	case "minutes":
		mult = time.Minute
	case "hours":
		mult = time.Hour
	case "days":
		mult = 24 * time.Hour
	}
	d := time.Duration(amount * float64(mult))
	if d > maxWait {
		d = maxWait
	}
	return d
}

var units = []nodes.Option{{Value: "seconds", Label: "Seconds"}, {Value: "minutes", Label: "Minutes"},
	{Value: "hours", Label: "Hours"}, {Value: "days", Label: "Days"}}

// ParseWhen reads a date and time: RFC 3339, or "2006-01-02 15:04[:05]" and
// "2006-01-02" in loc.
func ParseWhen(s string, loc *time.Location) (time.Time, error) {
	s = strings.TrimSpace(s)
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, nil
	}
	for _, layout := range []string{"2006-01-02T15:04:05", "2006-01-02 15:04:05", "2006-01-02T15:04", "2006-01-02 15:04", "2006-01-02"} {
		if t, err := time.ParseInLocation(layout, s, loc); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("%q is not a date and time (use 2026-12-31T18:00:00Z or 2026-12-31 18:00)", s)
}

func waitNode() nodes.Node {
	show := func(v ...string) map[string][]string { return map[string][]string{"mode": v} }
	return define(nodes.Descriptor{
		Type: "core.wait", DisplayName: "Wait", Category: "logic", Icon: "timer", Kind: nodes.KindLogic,
		Description: "Pauses the run for a while, until a date and time, or until its resume address is called.",
		Params: []nodes.ParamSpec{
			{Name: "mode", Label: "Wait", Type: nodes.TOptions, Default: "duration", NoExpr: true, Options: []nodes.Option{
				{Value: "duration", Label: "For an amount of time"},
				{Value: "until", Label: "Until a date and time"},
				{Value: "webhook", Label: "Until its address is called"}}},
			{Name: "amount", Label: "Amount", Type: nodes.TNumber, Default: 5, ShowIf: show("duration")},
			{Name: "unit", Label: "Unit", Type: nodes.TOptions, Default: "seconds", NoExpr: true, Options: units, ShowIf: show("duration")},
			{Name: "until", Label: "Date and time", Type: nodes.TString, Placeholder: "2026-12-31 18:00 or {{ $json.sendAt }}", ShowIf: show("until")},
			{Name: "timezone", Label: "Timezone", Type: nodes.TString, Placeholder: "America/Sao_Paulo", NoExpr: true, ShowIf: show("until"),
				Description: "For dates without an offset; empty uses the server's."},
			{Name: "timeout", Label: "Give up after", Type: nodes.TNumber, Default: 0, ShowIf: show("webhook"),
				Description: "0 waits as long as the run may (up to 30 days)."},
			{Name: "timeoutUnit", Label: "Unit", Type: nodes.TOptions, Default: "hours", NoExpr: true, Options: units, ShowIf: show("webhook")},
			{Name: "onTimeout", Label: "When it gives up", Type: nodes.TOptions, Default: "continue", NoExpr: true, ShowIf: show("webhook"), Options: []nodes.Option{
				{Value: "continue", Label: "Continue without the call"}, {Value: "fail", Label: "Fail the run"}}},
		},
		AgentHints: `Modes: "duration" ({"mode":"duration","amount":2,"unit":"hours"}), "until" ({"mode":"until","until":"{{ $json.sendAt }}","timezone":"America/Sao_Paulo"}; ` +
			`a past date continues at once), "webhook" ({"mode":"webhook","timeout":24,"timeoutUnit":"hours"}): the run waits until anyone calls ` +
			`{{ $execution.resumeUrl }} (any method; send that address in an earlier step, e.g. an e-mail). The call's data is added to each item as ` +
			`"resume": {"body","query","headers","method"}; on timeout items get "resume": null. Waits survive no server restart and last at most 30 days.`,
	}, func(c nodes.Context) (nodes.Result, error) {
		in := c.Input()
		mode, _ := c.Raw("mode").(string)
		var d time.Duration
		switch mode {
		case "webhook":
			f, err := flowOf(c)
			if err != nil {
				return nil, err
			}
			amount, _ := c.Number("timeout", 0)
			unit, _ := c.Raw("timeoutUnit").(string)
			timeout := maxWait
			if amount > 0 {
				timeout = unitDuration(amount, unit)
			}
			c.Log("resume address: %s", f.Links().Resume)
			ans, err := f.Suspend(nodes.WaitRequest{Kind: "webhook", Timeout: timeout})
			var resume any
			switch {
			case errors.Is(err, nodes.ErrWaitTimeout):
				if v, _ := c.Raw("onTimeout").(string); v == "fail" {
					return nil, errors.New("nobody called the resume address in time")
				}
			case err != nil:
				return nil, err
			default:
				resume = ans.Data
			}
			out := make([]domain.Item, 0, len(in))
			for _, it := range in {
				m := copyItem(it)
				m["resume"] = resume
				out = append(out, m)
			}
			if len(out) == 0 {
				out = append(out, domain.Item{"resume": resume})
			}
			return nodes.Main(out), nil
		case "until":
			s, err := c.String("until", 0)
			if err != nil {
				return nil, err
			}
			loc := time.Local
			if tz, _ := c.Raw("timezone").(string); tz != "" {
				if loc, err = time.LoadLocation(tz); err != nil {
					return nil, fmt.Errorf("unknown timezone %q", tz)
				}
			}
			at, err := ParseWhen(s, loc)
			if err != nil {
				return nil, err
			}
			d = time.Until(at)
			if d > maxWait {
				return nil, fmt.Errorf("%s is more than 30 days away", at.Format(time.RFC3339))
			}
		default:
			amount, _ := c.Number("amount", 0)
			unit, _ := c.Raw("unit").(string)
			d = unitDuration(amount, unit)
		}
		if d <= 0 {
			return nodes.Main(in), nil
		}
		// Short pauses just sleep; longer ones pause the run (its time limit
		// stops counting and it shows as waiting).
		if d <= time.Minute {
			select {
			case <-time.After(d):
			case <-c.Ctx().Done():
				return nil, c.Ctx().Err()
			}
			return nodes.Main(in), nil
		}
		f, err := flowOf(c)
		if err != nil {
			return nil, err
		}
		c.Log("waiting until %s", time.Now().Add(d).UTC().Format(time.RFC3339))
		if _, err := f.Suspend(nodes.WaitRequest{Kind: "time", Timeout: d}); err != nil && !errors.Is(err, nodes.ErrWaitTimeout) {
			return nil, err
		}
		return nodes.Main(in), nil
	})
}

func numberOf(v any) float64 {
	f, _ := toFloat(v)
	return f
}

func approvalNode() nodes.Node {
	return define(nodes.Descriptor{
		Type: "core.approval", DisplayName: "Ask for approval", Category: "logic", Icon: "user-check", Kind: nodes.KindLogic,
		Description: "Pauses the run until a person approves or rejects it on the approval page, then continues on the matching output.",
		Risk:        nodes.RiskRead,
		Outputs:     []string{"approved", "rejected", "timeout"},
		Params: []nodes.ParamSpec{
			{Name: "title", Label: "Title", Type: nodes.TString, Placeholder: "Approval needed", Description: "Empty: a title in the visitor's language."},
			{Name: "message", Label: "Message", Type: nodes.TString, Required: true, Multiline: true,
				Placeholder: "Refund {{ $json.amount }} to {{ $json.customer }}?"},
			{Name: "approveLabel", Label: "Approve button", Type: nodes.TString, Placeholder: "Approve"},
			{Name: "rejectLabel", Label: "Reject button", Type: nodes.TString, Placeholder: "Reject"},
			{Name: "comment", Label: "Written answer", Type: nodes.TOptions, Default: "optional", NoExpr: true, Options: []nodes.Option{
				{Value: "none", Label: "None"}, {Value: "optional", Label: "Optional"}, {Value: "required", Label: "Required"}}},
			{Name: "showData", Label: "Show the item's data", Type: nodes.TBoolean, Default: false, NoExpr: true,
				Description: "Shows the first item's fields on the approval page."},
			{Name: "timeout", Label: "Give up after", Type: nodes.TNumber, Default: 0,
				Description: "0 waits as long as the run may (up to 30 days)."},
			{Name: "timeoutUnit", Label: "Unit", Type: nodes.TOptions, Default: "hours", NoExpr: true, Options: units},
		},
		AgentHints: `Human in the loop. The run pauses until someone answers on the approval page {{ $execution.approvalUrl }} ` +
			`(send that address in an earlier step: e-mail, Telegram...) or with "capi workflow execution waits". Members also answer via ` +
			`POST /api/v1/workspaces/{ws}/waits/{id}. Outputs: "approved", "rejected", "timeout". Every item gets ` +
			`"approval": {"decision":"approved|rejected|timeout","comment":"...","answeredAt":ISO}. Expressions use the first item. ` +
			`Example: {"title":"Refund","message":"Refund {{ $json.amount }} to {{ $json.customer }}?","comment":"optional","timeout":24,"timeoutUnit":"hours"}.`,
	}, func(c nodes.Context) (nodes.Result, error) {
		f, err := flowOf(c)
		if err != nil {
			return nil, err
		}
		in := c.Input()
		info := map[string]any{}
		for _, k := range []string{"title", "message", "approveLabel", "rejectLabel"} {
			s, err := c.String(k, 0)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", k, err)
			}
			info[k] = s
		}
		info["comment"], _ = c.Raw("comment").(string)
		if show, _ := c.Bool("showData", 0); show && len(in) > 0 {
			info["data"] = in[0]
		}
		amount, _ := c.Number("timeout", 0)
		unit, _ := c.Raw("timeoutUnit").(string)
		timeout := maxWait
		if amount > 0 {
			timeout = unitDuration(amount, unit)
		}
		c.Log("approval page: %s", f.Links().Approval)
		ans, err := f.Suspend(nodes.WaitRequest{Kind: "approval", Timeout: timeout, Info: info})
		decision := "timeout"
		approval := map[string]any{"answeredAt": time.Now().UTC().Format(time.RFC3339)}
		switch {
		case errors.Is(err, nodes.ErrWaitTimeout):
		case err != nil:
			return nil, err
		default:
			decision = "rejected"
			if d, _ := ans.Data["decision"].(string); d == "approved" {
				decision = "approved"
			}
			approval["comment"], _ = ans.Data["comment"].(string)
			if by, ok := ans.Data["answeredBy"].(string); ok && by != "" {
				approval["answeredBy"] = by
			}
		}
		approval["decision"] = decision
		c.Log("decision: %s", decision)
		out := make([]domain.Item, 0, len(in))
		for _, it := range in {
			m := copyItem(it)
			m["approval"] = approval
			out = append(out, m)
		}
		if len(out) == 0 {
			out = append(out, domain.Item{"approval": approval})
		}
		res := nodes.Result{"approved": {}, "rejected": {}, "timeout": {}}
		res[decision] = out
		return res, nil
	})
}

func errorTrigger() nodes.Node {
	return define(nodes.Descriptor{
		Type: "trigger.error", DisplayName: "When a workflow fails", Category: "trigger", Icon: "siren", Kind: nodes.KindTrigger,
		Description: "Starts this workflow when a run of another workflow fails, if that workflow names this one as its error workflow in its settings.",
		AgentHints: `Start node of an error-handling workflow. Other workflows point to it with their setting errorWorkflowId ` +
			`(REST PATCH /workflows/{id} {"errorWorkflowId":"..."}, YAML "error_workflow: <name>"). Only failed runs of published versions call it. ` +
			`Output item: {"workflow":{"id","name"},"execution":{"id","mode","error","startedAt","failedAt"},` +
			`"failedNode":{"id","name","type","error"},"message":"...","code":"<code of a Stop with error step, or empty>"}. ` +
			`Typical use: send {{ $json.workflow.name }} failed: {{ $json.message }} to a chat.`,
	}, passTrigger)
}
