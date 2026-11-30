package cli

import (
	"bytes"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/neusbox/neu_box/native/client/internal/api"
)

// fakeNode 搭一个"本机"：临时目录里的 daemon、可脚本化的命令回放。
type fakeNode struct {
	daemon   string
	config   string
	legacy   string
	commands []recordedCommand
	codes    []int
	runErr   error
	output   OutputFn
	// selfCheck 是维护模式探测（-o 捕获输出）的答案；空表示旧版不支持。
	selfCheck string
	run       RunFn
}

type recordedCommand struct {
	path string
	argv []string
	env  []string
}

func (fake *fakeNode) record(path string, argv []string, env []string) (int, error) {
	fake.commands = append(fake.commands, recordedCommand{path, append([]string{}, argv...), env})
	if fake.runErr != nil {
		return -1, fake.runErr
	}
	code := 0
	if len(fake.codes) > 0 {
		code = fake.codes[0]
		fake.codes = fake.codes[1:]
	}
	return code, nil
}

func (fake *fakeNode) last() recordedCommand {
	if len(fake.commands) == 0 {
		return recordedCommand{}
	}
	return fake.commands[len(fake.commands)-1]
}

func (fake *fakeNode) joined() []string {
	rendered := make([]string, 0, len(fake.commands))
	for _, command := range fake.commands {
		rendered = append(rendered, strings.Join(command.argv, " "))
	}
	return rendered
}

func (fake *fakeNode) hasMaintenance() bool {
	return fake.selfCheck != ""
}

// rpmAnswers 按 args 前缀返回 rpm 输出；没配的查询一律失败（表示未安装）。
func (fake *fakeNode) rpmAnswers(t *testing.T, answers map[string]string) OutputFn {
	t.Helper()
	return func(path string, args ...string) ([]byte, error) {
		key := strings.Join(args, " ")
		for prefix, answer := range answers {
			if strings.HasPrefix(key, prefix) {
				return []byte(answer), nil
			}
		}
		return nil, errors.New("no such package")
	}
}

func newFakeNode(t *testing.T) *fakeNode {
	t.Helper()
	directory := t.TempDir()
	fake := &fakeNode{config: filepath.Join(directory, "worker.env")}
	fake.daemon = filepath.Join(directory, "neuboxd")
	if err := os.WriteFile(fake.daemon, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fake.config, []byte("NEU_BOX_PORT=59075\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	fake.selfCheck = `{"role":"worker","maintenance_mode":"embedded",` +
		`"capabilities":["node-local-maintenance"],"api_version":2,"schema_version":8}`
	fake.run = fake.record
	return fake
}

// dispatchOutput 把 rpm 查询与维护模式探测分流到不同答案。
func (fake *fakeNode) dispatchOutput(t *testing.T, answers map[string]string) OutputFn {
	t.Helper()
	rpm := fake.rpmAnswers(t, answers)
	return func(path string, args ...string) ([]byte, error) {
		if strings.Contains(strings.Join(args, " "), "__node_maintenance__") {
			if fake.selfCheck == "" {
				return nil, errors.New("unknown command")
			}
			return []byte(fake.selfCheck), nil
		}
		return rpm(path, args...)
	}
}

// nodeApplication 组装一个使用假本机布局的 app；worker URL 指向不可达地址，
// 任何管理员动作若走了远程都会在用例里暴露出来。
func nodeApplication(t *testing.T, fake *fakeNode, answers map[string]string) (*app, *bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	application, out, errOut := testApplication("http://127.0.0.1:1")
	application.geteuid = func() int { return 0 }
	application.environ = func() []string { return []string{"PATH=/usr/bin"} }
	application.runFn = func(path string, argv []string, env []string) (int, error) {
		return fake.run(path, argv, env)
	}
	application.node = &nodeConfig{
		daemon:        fake.daemon,
		workerConfig:  fake.config,
		legacyControl: []string{filepath.Join(filepath.Dir(fake.daemon), "neuboxctl")},
	}
	application.lookPath = func(file string) (string, error) {
		switch file {
		case "sudo", "dnf", "rpm", "systemctl":
			return "/usr/bin/" + file, nil
		}
		return "", errors.New("not found: " + file)
	}
	if fake.output != nil {
		application.outputFn = fake.output
		application.probeFn = fake.output
	} else {
		dispatcher := fake.dispatchOutput(t, answers)
		application.outputFn = dispatcher
		application.probeFn = dispatcher
	}
	return application, out, errOut
}

func TestNodeHelpIsDiscoverable(t *testing.T) {
	application, out, _ := nodeApplication(t, newFakeNode(t), nil)
	if code := application.run([]string{"node"}); code != 0 {
		t.Fatalf("exit=%d", code)
	}
	for _, expected := range []string{
		"neubox node — 本机节点维护",
		"只作用于运行命令的这台机器",
		"neubox node update",
		"--config PATH",
	} {
		if !strings.Contains(out.String(), expected) {
			t.Fatalf("node help 缺少 %q:\n%s", expected, out.String())
		}
	}
}

func TestMainHelpMentionsNodeCommands(t *testing.T) {
	application, out, _ := testApplication("http://127.0.0.1:1")
	if code := application.run([]string{"help"}); code != 0 {
		t.Fatalf("exit=%d", code)
	}
	if !strings.Contains(out.String(), "neubox node update") {
		t.Fatalf("主帮助没有提到 node update:\n%s", out.String())
	}
	if code := application.run([]string{"help", "node"}); code != 0 {
		t.Fatalf("help node exit=%d", code)
	}
}

func TestNodeMaintenanceForwardsToLocalDaemonMaintenanceMode(t *testing.T) {
	fake := newFakeNode(t)
	application, _, _ := nodeApplication(t, fake, nil)

	if code := application.run([]string{"node", "setup", "--timeout", "30", "--restart-docker"}); code != 0 {
		t.Fatalf("exit=%d", code)
	}
	command := fake.last()
	if command.path != fake.daemon {
		t.Fatalf("维护动作必须执行本机 daemon %q，实际 %q", fake.daemon, command.path)
	}
	want := []string{
		fake.daemon, "--config", fake.config, "__node_maintenance__",
		"setup", "--timeout", "30", "--restart-docker",
	}
	if strings.Join(command.argv, " ") != strings.Join(want, " ") {
		t.Fatalf("argv=%v，期望 %v", command.argv, want)
	}
	if !hasEnv(command.env, "NEU_BOX_NODE_ACTION=setup") {
		t.Fatalf("缺少维护动作环境标记: %v", command.env)
	}
}

// --config 写在动作后面时也要提到维护模式之前，否则会被动作自己的解析器拒掉。
func TestNodeMaintenanceHoistsConfigOption(t *testing.T) {
	fake := newFakeNode(t)
	application, _, _ := nodeApplication(t, fake, nil)
	custom := filepath.Join(t.TempDir(), "custom.env")

	if code := application.run([]string{"node", "db", "status", "--config", custom}); code != 0 {
		t.Fatalf("exit=%d", code)
	}
	want := []string{
		fake.daemon, "--config", custom, "__node_maintenance__", "db", "status",
	}
	if strings.Join(fake.last().argv, " ") != strings.Join(want, " ") {
		t.Fatalf("argv=%v，期望 %v", fake.last().argv, want)
	}
}

func TestNodeMaintenanceAcceptsConfigBeforeAction(t *testing.T) {
	fake := newFakeNode(t)
	application, _, _ := nodeApplication(t, fake, nil)
	custom := filepath.Join(t.TempDir(), "before.env")

	if code := application.run([]string{"node", "--config", custom, "setup"}); code != 0 {
		t.Fatalf("exit=%d", code)
	}
	want := []string{fake.daemon, "--config", custom, "__node_maintenance__", "setup"}
	if strings.Join(fake.last().argv, " ") != strings.Join(want, " ") {
		t.Fatalf("argv=%v，期望 %v", fake.last().argv, want)
	}
}

// 尾部缺值必须报用法错误，且不执行任何动作（之前会被静默吃掉）。
func TestNodeConfigWithoutValueIsAUsageError(t *testing.T) {
	for _, args := range [][]string{
		{"node", "setup", "--config"},
		{"node", "status", "--config"},
		{"node", "update", "--config"},
		// 空值、纯空白、紧跟另一个选项都算缺值。
		{"node", "setup", "--config", ""},
		{"node", "setup", "--config", "   "},
		{"node", "setup", "--config", "--timeout", "30"},
		{"node", "setup", "--config="},
		{"node", "setup", "--config=  "},
	} {
		fake := newFakeNode(t)
		application, _, errOut := nodeApplication(t, fake, nil)
		if code := application.run(args); code != 2 {
			t.Fatalf("%v exit=%d，期望 2", args, code)
		}
		if len(fake.commands) != 0 {
			t.Fatalf("%v 不应执行任何动作: %v", args, fake.joined())
		}
		if !strings.Contains(errOut.String(), "--config 缺少参数") {
			t.Fatalf("%v 缺少清楚报错: %s", args, errOut.String())
		}
	}
}

func TestNodeMaintenancePropagatesExitCodeAndFailure(t *testing.T) {
	fake := newFakeNode(t)
	fake.codes = []int{3}
	application, _, errOut := nodeApplication(t, fake, nil)

	if code := application.run([]string{"node", "pause"}); code != 3 {
		t.Fatalf("退出码必须原样透传，得到 %d", code)
	}
	fake.runErr = errors.New("exec failed")
	if code := application.run([]string{"node", "pause"}); code != 1 {
		t.Fatalf("执行失败应为 1，得到 %d", code)
	}
	if !strings.Contains(errOut.String(), "exec failed") {
		t.Fatalf("缺少错误信息: %s", errOut.String())
	}
}

// 客户端不自动提权：非 root 时明确提示用 sudo，且不执行任何命令。
func TestNodeWriteActionAsNonRootAsksForSudoInsteadOfEscalating(t *testing.T) {
	fake := newFakeNode(t)
	application, _, errOut := nodeApplication(t, fake, nil)
	application.geteuid = func() int { return 1000 }

	for _, action := range []string{"setup", "pause", "resume", "db", "sandbox", "test"} {
		if code := application.run([]string{"node", action}); code != 1 {
			t.Fatalf("%s exit=%d", action, code)
		}
	}
	if len(fake.commands) != 0 {
		t.Fatalf("不应执行任何命令（尤其不能自动 sudo）: %v", fake.joined())
	}
	if !strings.Contains(errOut.String(), "sudo neubox node") {
		t.Fatalf("缺少 sudo 提示: %s", errOut.String())
	}
}

// 只读的 status 不需要 root。
func TestNodeStatusDoesNotRequireRoot(t *testing.T) {
	fake := newFakeNode(t)
	application, _, _ := nodeApplication(t, fake, map[string]string{})
	application.geteuid = func() int { return 1000 }
	if code := application.run([]string{"node", "status"}); code != 0 {
		t.Fatalf("exit=%d", code)
	}
}

func TestNodeReportsMissingComponentWithoutRemoteFallback(t *testing.T) {
	application, _, errOut := testApplication("http://192.0.2.10:59075")
	application.geteuid = func() int { return 0 }
	application.node = &nodeConfig{
		daemon:       filepath.Join(t.TempDir(), "missing-neuboxd"),
		workerConfig: "/etc/neu-box/worker.env",
	}
	called := false
	application.runFn = func(string, []string, []string) (int, error) {
		called = true
		return 0, nil
	}

	for _, action := range []string{"setup", "pause", "resume", "db", "sandbox", "test"} {
		if code := application.run([]string{"node", action}); code != 1 {
			t.Fatalf("%s exit=%d", action, code)
		}
	}
	if called {
		t.Fatal("缺少节点组件时不应执行任何命令")
	}
	if !strings.Contains(errOut.String(), "本机没有安装节点组件") {
		t.Fatalf("缺少清楚的报错: %s", errOut.String())
	}
}

// node status 的健康检查只连 loopback；NEU_BOX_URL 指向的服务绝不能被访问。
func TestNodeStatusHealthIsLocalOnly(t *testing.T) {
	remoteHits := 0
	remote := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		remoteHits++
		writeJSON(t, writer, http.StatusOK, map[string]any{
			"status": "ok", "role": "remote-worker", "api_version": 2, "schema_version": 8,
		})
	}))
	defer remote.Close()

	local := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path != "/healthz" {
			t.Errorf("unexpected local path: %s", request.URL.Path)
		}
		writeJSON(t, writer, http.StatusOK, map[string]any{
			"status": "ok", "role": "worker", "api_version": 2,
			"version": "0.5.0", "schema_version": 8,
		})
	}))
	defer local.Close()

	fake := newFakeNode(t)
	// worker.env 里的端口指向本机 loopback 服务。
	port := strings.TrimPrefix(local.URL, "http://127.0.0.1:")
	if err := os.WriteFile(fake.config, []byte("NEU_BOX_PORT="+port+"\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	application, out, _ := nodeApplication(t, fake, map[string]string{
		"-q --queryformat": "neuboxd\t0.5.0\t1\t" + rpmArchitecture() + "\n",
		"is-active":        "active\n",
	})
	// 远端地址是另一个真实服务：如果实现偷用 NEU_BOX_URL，这里会被命中。
	application.config.workerURL = remote.URL
	application.worker = api.NewClient(remote.URL)
	application.nodeWorkerClient = nil

	if code := application.run([]string{"node", "status"}); code != 0 {
		t.Fatalf("exit=%d", code)
	}
	if remoteHits != 0 {
		t.Fatalf("node status 访问了 NEU_BOX_URL 指向的远端服务 %d 次", remoteHits)
	}
	rendered := out.String()
	for _, expected := range []string{
		"local（只管理本机）", fake.daemon, "0.5.0-1." + rpmArchitecture(), "active",
		"embedded", "api_version 2", "schema_version 8", "local-worker-port",
	} {
		if !strings.Contains(rendered, expected) {
			t.Fatalf("node status 缺少 %q:\n%s", expected, rendered)
		}
	}
}

// node status --json 必须是单一 JSON 对象：探测不能把帮助文本写进 stdout。
func TestNodeStatusJSONIsASingleObjectDespiteProbes(t *testing.T) {
	fake := newFakeNode(t)
	application, out, errOut := nodeApplication(t, fake, map[string]string{
		"is-active": "inactive\n",
	})
	if code := application.run([]string{"node", "status", "--json"}); code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, errOut.String())
	}
	var payload map[string]any
	if err := api.DecodeJSON(out.Bytes(), &payload); err != nil {
		t.Fatalf("stdout 不是单一 JSON 对象: %v\n%s", err, out.String())
	}
	if payload["mode"] != "local" {
		t.Fatalf("mode=%v", payload["mode"])
	}
}

func TestNodeStatusDetectsLegacyMaintenance(t *testing.T) {
	fake := newFakeNode(t)
	legacy := filepath.Join(filepath.Dir(fake.daemon), "neuboxctl")
	if err := os.WriteFile(legacy, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	// 旧 daemon 不认隐藏维护模式：探测失败。
	fake.selfCheck = ""
	application, out, _ := nodeApplication(t, fake, map[string]string{"is-active": "inactive\n"})
	application.node.legacyControl = []string{legacy}

	if code := application.run([]string{"node", "status"}); code != 0 {
		t.Fatalf("exit=%d", code)
	}
	if !strings.Contains(out.String(), "legacy") {
		t.Fatalf("未识别旧版维护入口:\n%s", out.String())
	}
}

func TestNodeVersionJSONAdvertisesProtocolNotSemver(t *testing.T) {
	application, out, _ := testApplication("http://127.0.0.1:1")
	if code := application.run([]string{"--json", "version"}); code != 0 {
		t.Fatalf("exit=%d", code)
	}
	for _, expected := range []string{"\"version\"", "\"api_version\": 2", "node-local-maintenance"} {
		if !strings.Contains(out.String(), expected) {
			t.Fatalf("version JSON 缺少 %q: %s", expected, out.String())
		}
	}
}

// 维护动作没有机器可读协议，--json 必须明确拒绝，而不是输出伪 JSON。
func TestNodeMaintenanceRejectsJSONExplicitly(t *testing.T) {
	for _, args := range [][]string{
		{"--json", "node", "setup"},
		{"node", "setup", "--json"},
		{"--json", "node", "update", "x.rpm"},
	} {
		fake := newFakeNode(t)
		application, _, errOut := nodeApplication(t, fake, nil)
		if code := application.run(args); code != 2 {
			t.Fatalf("%v exit=%d，期望 2", args, code)
		}
		if len(fake.commands) != 0 {
			t.Fatalf("%v 不应执行任何动作: %v", args, fake.joined())
		}
		if !strings.Contains(errOut.String(), "--json") {
			t.Fatalf("%v 缺少拒绝说明: %s", args, errOut.String())
		}
	}
}

func hasEnv(environment []string, expected string) bool {
	for _, entry := range environment {
		if entry == expected {
			return true
		}
	}
	return false
}

// `neubox node --help` 必须打印 node 自己的帮助，而不是根帮助。
func TestNodeHelpFlagsDoNotPrintRootHelp(t *testing.T) {
	for _, args := range [][]string{
		{"node", "--help"},
		{"node", "-h"},
		{"node", "help"},
		{"help", "node"},
	} {
		application, out, errOut := testApplication("http://127.0.0.1:1")
		// 完全没有节点组件也要能看帮助。
		application.node = &nodeConfig{
			daemon:       filepath.Join(t.TempDir(), "missing"),
			workerConfig: "/etc/neu-box/worker.env",
		}
		if code := application.run(args); code != 0 {
			t.Fatalf("%v exit=%d stderr=%s", args, code, errOut.String())
		}
		rendered := out.String()
		if !strings.Contains(rendered, "neubox node — 本机节点维护") {
			t.Fatalf("%v 没有打印 node 帮助:\n%s", args, rendered)
		}
		if strings.Contains(rendered, "终端沙盒:") {
			t.Fatalf("%v 打印了根帮助:\n%s", args, rendered)
		}
	}
}

// `neubox docker --help` 保持原行为（根帮助，Docker 子命令就是根命令面）。
func TestDockerHelpStillPrintsRootHelp(t *testing.T) {
	application, out, _ := testApplication("http://127.0.0.1:1")
	if code := application.run([]string{"docker", "--help"}); code != 0 {
		t.Fatalf("exit=%d", code)
	}
	if !strings.Contains(out.String(), "终端沙盒:") {
		t.Fatalf("docker --help 应为根帮助:\n%s", out.String())
	}
}

// 配置优先级：显式 --config > NEU_BOX_CONFIG > 安装默认。
func TestNodeConfigPrecedenceEnvThenExplicit(t *testing.T) {
	directory := t.TempDir()
	envConfig := filepath.Join(directory, "from-env.env")
	explicit := filepath.Join(directory, "explicit.env")

	// 只设环境变量：应选 NEU_BOX_CONFIG 指向的文件。
	fake := newFakeNode(t)
	application, _, _ := nodeApplication(t, fake, nil)
	application.getenv = func(name string) string {
		if name == "NEU_BOX_CONFIG" {
			return envConfig
		}
		return ""
	}
	if code := application.run([]string{"node", "setup"}); code != 0 {
		t.Fatalf("exit=%d", code)
	}
	if !strings.Contains(strings.Join(fake.last().argv, " "), "--config "+envConfig) {
		t.Fatalf("未使用 NEU_BOX_CONFIG: %v", fake.last().argv)
	}

	// 显式 --config 必须压过环境变量。
	fake = newFakeNode(t)
	application, _, _ = nodeApplication(t, fake, nil)
	application.getenv = func(name string) string {
		if name == "NEU_BOX_CONFIG" {
			return envConfig
		}
		return ""
	}
	if code := application.run([]string{"node", "setup", "--config", explicit}); code != 0 {
		t.Fatalf("exit=%d", code)
	}
	joined := strings.Join(fake.last().argv, " ")
	if !strings.Contains(joined, "--config "+explicit) || strings.Contains(joined, envConfig) {
		t.Fatalf("显式 --config 应覆盖环境变量: %v", fake.last().argv)
	}
}

// node status 也要按同样优先级选择配置文件（读端口时不认 NEU_BOX_URL）。
func TestNodeStatusUsesEnvConfigForLocalPort(t *testing.T) {
	directory := t.TempDir()
	envConfig := filepath.Join(directory, "env.env")
	if err := os.WriteFile(envConfig, []byte("NEU_BOX_PORT=61234\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	fake := newFakeNode(t)
	application, out, _ := nodeApplication(t, fake, map[string]string{"is-active": "inactive\n"})
	application.getenv = func(name string) string {
		if name == "NEU_BOX_CONFIG" {
			return envConfig
		}
		return ""
	}

	if code := application.run([]string{"node", "status"}); code != 0 {
		t.Fatalf("exit=%d", code)
	}
	if !strings.Contains(out.String(), "61234") {
		t.Fatalf("node status 未按 NEU_BOX_CONFIG 读端口:\n%s", out.String())
	}
}
