package script

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"capivaraflow/internal/container"
)

// Runtime describes a language the Code block can run in a container. The
// list is open-ended: administrators add languages in the configuration
// (code_runtimes) with an image and a command.
//
// Two protocols exist:
//   - "wrapped": a harness shipped by capivaraflow runs the code as a function body
//     with the same globals as JavaScript (items, item, nodes, vars, …) and the
//     code returns its result. Used by Python and Node.js.
//   - "stdio" (default): the program reads its input from /capivaraflow/input.json
//     ({"items":[…], "item":…, "vars":…}) and prints the result as JSON on
//     stdout; whatever it writes to stderr goes to the execution log. Any
//     language works this way.
type Runtime struct {
	ID       string   `json:"id" mapstructure:"id"`
	Label    string   `json:"label" mapstructure:"label"`
	Image    string   `json:"image" mapstructure:"image"`
	File     string   `json:"file" mapstructure:"file"`         // code file name, e.g. main.go
	Cmd      []string `json:"cmd" mapstructure:"cmd"`           // run command; {file} and {input} are replaced
	Protocol string   `json:"protocol" mapstructure:"protocol"` // stdio | wrapped
	Editor   string   `json:"editor" mapstructure:"editor"`     // syntax highlighting: javascript | python | go | ruby | php | shell | sql | json | ""
	Starter  string   `json:"starter" mapstructure:"starter"`
	Env      []string `json:"env" mapstructure:"env"`
	Network  bool     `json:"network" mapstructure:"network"` // allow network access (off by default)
	harness  map[string]string
}

const runDir = "/capivaraflow"

// BuiltinRuntimes are the languages capivaraflow knows out of the box. Images are
// official, small (alpine) variants and are downloaded on first use.
func BuiltinRuntimes() []Runtime {
	return []Runtime{
		{ID: "python", Label: "Python", Image: "python:3.13-alpine", File: "main.py", Protocol: "wrapped", Editor: "python",
			Cmd:     []string{"python3", "-I", runDir + "/runner.py", "{input}", "{file}"},
			harness: map[string]string{"runner.py": pythonRunner},
			Starter: "# items: [{\"json\": {...}}]\nfor item in items:\n    item[\"json\"][\"processed\"] = True\nreturn items"},
		{ID: "node", Label: "Node.js", Image: "node:22-alpine", File: "main.js", Protocol: "wrapped", Editor: "javascript",
			Cmd:     []string{"node", runDir + "/harness.js", "{input}", "{file}"},
			harness: map[string]string{"harness.js": nodeHarness},
			Starter: "// Full Node.js: require() built-in modules, await, Buffer…\n// items: [{ json: {...} }]\nconst crypto = require('crypto');\nreturn items.map(item => ({ json: { ...item.json, id: crypto.randomUUID() } }));"},
		{ID: "shell", Label: "Shell", Image: "alpine:3.21", File: "main.sh", Editor: "shell",
			Cmd:     []string{"sh", "{file}"},
			Starter: "# Input: /capivaraflow/input.json. Print the result as JSON.\n# Messages on stderr go to the execution log.\necho \"running on $(uname -m)\" >&2\necho '[{\"json\": {\"message\": \"hello from the shell\"}}]'"},
		{ID: "go", Label: "Go", Image: "golang:1.24-alpine", File: "main.go", Editor: "go",
			Cmd:     []string{"go", "run", "{file}"},
			Env:     []string{"HOME=/tmp", "GOCACHE=/tmp/go-cache", "GOPATH=/tmp/go", "GOTOOLCHAIN=local", "CGO_ENABLED=0"},
			Starter: "package main\n\nimport (\n\t\"encoding/json\"\n\t\"os\"\n)\n\n// Reads /capivaraflow/input.json and prints the result as JSON.\nfunc main() {\n\tvar in struct {\n\t\tItems []map[string]any `json:\"items\"`\n\t}\n\traw, _ := os.ReadFile(\"/capivaraflow/input.json\")\n\t_ = json.Unmarshal(raw, &in)\n\tout := []map[string]any{}\n\tfor _, it := range in.Items {\n\t\tit[\"processed\"] = true\n\t\tout = append(out, map[string]any{\"json\": it})\n\t}\n\t_ = json.NewEncoder(os.Stdout).Encode(out)\n}\n"},
		{ID: "ruby", Label: "Ruby", Image: "ruby:3.4-alpine", File: "main.rb", Editor: "ruby",
			Cmd:     []string{"ruby", "{file}"},
			Starter: "require 'json'\n# Reads /capivaraflow/input.json and prints the result as JSON.\ninput = JSON.parse(File.read('/capivaraflow/input.json'))\nout = (input['items'] || []).map { |it| { json: it.merge('processed' => true) } }\nputs JSON.generate(out)"},
		{ID: "php", Label: "PHP", Image: "php:8.4-cli-alpine", File: "main.php", Editor: "php",
			Cmd:     []string{"php", "{file}"},
			Starter: "<?php\n// Reads /capivaraflow/input.json and prints the result as JSON.\n$input = json_decode(file_get_contents('/capivaraflow/input.json'), true);\n$out = array_map(fn($it) => ['json' => $it + ['processed' => true]], $input['items'] ?? []);\necho json_encode($out);"},
	}
}

// MergeRuntimes adds configured runtimes to the built-in ones; a configured
// runtime with a built-in id replaces it (e.g. a different Python image).
func MergeRuntimes(extra []Runtime) ([]Runtime, error) {
	out := BuiltinRuntimes()
	idx := map[string]int{}
	for i, r := range out {
		idx[r.ID] = i
	}
	for _, r := range extra {
		r.ID = strings.TrimSpace(r.ID)
		if r.ID == "" || r.ID == "javascript" || r.Image == "" || len(r.Cmd) == 0 {
			return nil, fmt.Errorf("code runtime %q needs an id (not javascript), an image and a cmd", r.ID)
		}
		if r.Label == "" {
			r.Label = r.ID
		}
		if r.File == "" {
			r.File = "main"
		}
		if r.Protocol == "" {
			r.Protocol = "stdio"
		}
		if i, ok := idx[r.ID]; ok {
			if r.harness == nil {
				r.harness = out[i].harness
			}
			out[i] = r
		} else {
			idx[r.ID] = len(out)
			out = append(out, r)
		}
	}
	return out, nil
}

// RuntimeMap indexes runtimes by id.
func RuntimeMap(rs []Runtime) map[string]Runtime {
	m := make(map[string]Runtime, len(rs))
	for _, r := range rs {
		m[r.ID] = r
	}
	return m
}

// RuntimeIDs lists the ids, sorted, for messages.
func RuntimeIDs(m map[string]Runtime) []string {
	ids := make([]string, 0, len(m))
	for id := range m {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// ContainerRunner runs Code blocks in throwaway containers: no network unless
// the runtime asks for it, unprivileged user, memory and CPU limits, a
// timeout, and the container is removed afterwards.
type ContainerRunner struct {
	Engine   container.Engine
	Timeout  time.Duration
	MemoryMB int64
	CPUs     float64
}

// Run executes code with req as input. Logs go to log.
func (r *ContainerRunner) Run(ctx context.Context, rt Runtime, code string, req PythonRequest, labels map[string]string, log func(string)) (any, error) {
	if r == nil || r.Engine == nil {
		return nil, fmt.Errorf("%s runs in a container, and containers are unavailable on this server (see the server log)", rt.Label)
	}
	timeout := r.Timeout
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	announced := false
	if err := r.Engine.EnsureImage(ctx, rt.Image, container.Auth{}, false, func(format string, args ...any) {
		if !announced {
			log(fmt.Sprintf("downloading the %s runtime image %s (first use only)", rt.Label, rt.Image))
			announced = true
		}
		log(fmt.Sprintf(format, args...))
	}); err != nil {
		return nil, err
	}
	req.Code = ""
	input, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	files := map[string][]byte{runDir + "/input.json": input, runDir + "/" + rt.File: []byte(code)}
	for name, body := range rt.harness {
		files[runDir+"/"+name] = []byte(body)
	}
	cmd := make([]string, len(rt.Cmd))
	for i, a := range rt.Cmd {
		a = strings.ReplaceAll(a, "{file}", runDir+"/"+rt.File)
		cmd[i] = strings.ReplaceAll(a, "{input}", runDir+"/input.json")
	}
	env := map[string]string{"HOME": "/tmp"}
	for _, kv := range rt.Env {
		if k, v, ok := strings.Cut(kv, "="); ok {
			env[k] = v
		}
	}
	mem, cpus := r.MemoryMB, r.CPUs
	if mem <= 0 {
		mem = 512
	}
	if cpus <= 0 {
		cpus = 1
	}
	network := container.NetworkNone
	if rt.Network {
		// Internet, but not the server's own ports. The workspace's network
		// also lets code call its applications by name.
		network = container.NetworkFor("private", labels[container.LabelWorkspace])
		if r.Engine.Name() == "docker" {
			network = container.NetworkHost // the Docker engine has no workspace networks
		}
	}
	user := "65534:65534"
	if r.Engine.Name() != "docker" {
		user = "" // the built-in engine runs as the unprivileged capi local user already
	}
	spec := container.Spec{Image: rt.Image, Cmd: cmd, Env: env, WorkDir: "/tmp", User: user,
		MemoryMB: mem, CPUs: cpus, Network: network, Labels: labels, Files: files}
	res, err := r.Engine.RunOnce(ctx, spec)
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return nil, fmt.Errorf("%s code timed out after %s", rt.Label, timeout)
	}
	if err != nil {
		return nil, err
	}
	if rt.Protocol == "wrapped" {
		return parseWrapped(rt.Label, []byte(res.Stdout), res.Stderr, log)
	}
	for _, l := range splitLines(res.Stderr) {
		log(l)
	}
	if res.ExitCode != 0 {
		return nil, fmt.Errorf("%s program exited with code %d: %s", rt.Label, res.ExitCode, truncateStr(strings.TrimSpace(res.Stderr+"\n"+res.Stdout), 600))
	}
	out := strings.TrimSpace(res.Stdout)
	if out == "" {
		return []any{}, nil
	}
	var v any
	if err := json.Unmarshal([]byte(out), &v); err != nil {
		return nil, fmt.Errorf("%s program must print JSON on stdout (got %q)", rt.Label, truncateStr(out, 200))
	}
	return v, nil
}

// parseWrapped reads the {"result","logs","error","line"} reply of a harness.
func parseWrapped(label string, stdout []byte, stderr string, log func(string)) (any, error) {
	var out struct {
		Result any    `json:"result"`
		Error  string `json:"error"`
		Line   *int   `json:"line"`
		Logs   string `json:"logs"`
	}
	if err := json.Unmarshal(stdout, &out); err != nil {
		msg := strings.TrimSpace(stderr)
		if msg == "" {
			msg = strings.TrimSpace(string(stdout))
		}
		return nil, fmt.Errorf("%s: %s", strings.ToLower(label), truncateStr(msg, 600))
	}
	if log != nil {
		for _, l := range splitLines(out.Logs) {
			log(l)
		}
	}
	if out.Error != "" {
		if out.Line != nil {
			return nil, fmt.Errorf("line %d: %s", *out.Line, out.Error)
		}
		return nil, errors.New(out.Error)
	}
	return out.Result, nil
}

func splitLines(s string) []string {
	s = strings.TrimRight(s, "\n")
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

// nodeHarness runs Node.js code as the body of an async function with the
// same globals as the JavaScript sandbox, and replies like the Python runner.
const nodeHarness = `
const fs = require('fs');
const req = JSON.parse(fs.readFileSync(process.argv[2], 'utf8'));
const code = fs.readFileSync(process.argv[3], 'utf8');
const out = process.stdout.write.bind(process.stdout);
const logs = [];
const fmt = (a) => a.map((x) => (typeof x === 'string' ? x : JSON.stringify(x))).join(' ');
for (const k of ['log', 'info', 'warn', 'error', 'debug']) console[k] = (...a) => logs.push(fmt(a));
const wrap = (list) => (list || []).map((json) => ({ json }));
const items = wrap(req.items);
const item = req.item != null ? { json: req.item } : null;
const nodes = Object.fromEntries(Object.entries(req.nodes || {}).map(([k, v]) => [k, wrap(v)]));
const AsyncFunction = Object.getPrototypeOf(async function () {}).constructor;
(async () => {
  try {
    const fn = new AsyncFunction('items', 'item', '$json', 'nodes', 'vars', 'env', 'execution', 'workflow', 'require', code);
    const result = await fn(items, item, req.item ?? null, nodes, req.vars || {}, req.env || {}, req.execution || {}, req.workflow || {}, require);
    out(JSON.stringify({ result: result === undefined ? null : result, logs: logs.join('\n') }));
  } catch (e) {
    const m = /<anonymous>:(\d+):/.exec((e && e.stack) || '');
    out(JSON.stringify({ error: String((e && e.name ? e.name + ': ' : '') + (e && e.message ? e.message : e)), line: m ? Number(m[1]) - 2 : null, logs: logs.join('\n') }));
  }
})();
`
