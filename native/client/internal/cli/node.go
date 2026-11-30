package cli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"

	"github.com/neusbox/neu_box/native/client/internal/api"
)

// 本机节点维护（`neubox node ...`）。
//
// 维护实现仍在 Worker 侧（Python 的 setup/pause/db/sandbox/test），随 neuboxd
// 的 onedir 一起发布；这里只做转发。两者的约定是一个隐藏的维护模式：
//
//	neuboxd [--config CFG] __node_maintenance__ <action> [args...]
//
// 它是一次独立短进程，不启动后台服务、不产生远程管理员接口；daemon 作为
// systemd 服务时仍然只跑 `serve`。
//
// 关键约束：这些动作只作用于本机，**绝不**读取 NEU_BOX_URL 去访问别的节点。
// 本机健康检查只连 loopback 上 worker.env 配置的端口。
const (
	installedNodeDaemon   = "/usr/libexec/neu-box/neuboxd/neuboxd"
	installedWorkerConfig = "/etc/neu-box/worker.env"
	maintenanceToken      = "__node_maintenance__"
	nodeService           = "neuboxd.service"
	// 升级兼容：旧 RPM 把管理入口装在私有路径下。新包不再包含它，所以只在
	// 迁移窗口里用于"暂停旧 Worker"，之后一律走新的维护模式。
	legacyControlBin    = "/usr/libexec/neu-box/bin/neuboxctl"
	legacyControlBundle = "/usr/libexec/neu-box/neuboxctl/neuboxctl"
)

var nodeActions = []string{
	"status", "setup", "pause", "resume", "db", "sandbox", "test", "update",
}

// nodeConfig 是安装布局的可注入副本：测试用它指向临时目录，生产用默认值。
type nodeConfig struct {
	daemon        string
	workerConfig  string
	legacyControl []string
}

func (a *app) nodeConfigOrDefault() nodeConfig {
	nodes := nodeConfig{
		daemon:        installedNodeDaemon,
		workerConfig:  installedWorkerConfig,
		legacyControl: []string{legacyControlBin, legacyControlBundle},
	}
	if a.node != nil {
		nodes = *a.node
	}
	// 优先级：显式 --config > NEU_BOX_CONFIG > 安装默认。
	// NEU_BOX_CONFIG 指本机文件路径，与 NEU_BOX_URL 无关；维护子进程本来就
	// 认它，客户端这里先解析好再显式传给子进程，避免被默认值覆盖。
	if env := strings.TrimSpace(a.lookupEnv("NEU_BOX_CONFIG")); env != "" {
		nodes.workerConfig = env
	}
	return nodes
}

// lookupEnv 允许测试替换环境来源。
func (a *app) lookupEnv(name string) string {
	if a.getenv != nil {
		return a.getenv(name)
	}
	return os.Getenv(name)
}

func (a *app) runNode(args []string) int {
	if len(args) == 0 {
		a.printNodeHelp()
		return 0
	}
	// 全局选项可以出现在动作之前（`neubox node --config X setup`），所以先
	// 拆分出全局选项，再按第一个位置参数分派。缺值/未知选项在这里就报错，
	// 不做任何动作。
	nodes := a.nodeConfigOrDefault()
	invocation, err := parseNodeArguments(args, nodes.workerConfig)
	if err != nil {
		return a.usageError(err.Error())
	}
	if invocation.json {
		a.jsonOutput = true
	}
	if len(invocation.args) == 0 {
		a.printNodeHelp()
		return 0
	}
	return a.dispatchNode(invocation)
}

func (a *app) dispatchNode(invocation nodeInvocation) int {
	args := invocation.args
	switch args[0] {
	case "help", "-h", "--help":
		a.printNodeHelp()
		return 0
	case "status":
		return a.runNodeStatus(invocation.config, args[1:])
	case "update":
		return a.runNodeUpdate(invocation.config, args[1:])
	case "setup", "pause", "resume", "db", "sandbox", "test":
		return a.runNodeMaintenance(invocation.config, args[0], args[1:])
	default:
		return a.usageError("用法: neubox node <" + strings.Join(nodeActions, "|") + ">")
	}
}

// ── 全局选项解析 ────────────────────────────────────────────────

// nodeInvocation 是一次 `neubox node` 调用里解析出的全局选项与剩余参数。
type nodeInvocation struct {
	config string
	args   []string
	json   bool
}

// parseNodeArguments 统一解析 --config 与 --json，位置不限。
//
// 缺值必须报用法错误并**不执行任何动作**：之前尾部缺值会被静默吃掉。
func parseNodeArguments(args []string, fallbackConfig string) (nodeInvocation, error) {
	invocation := nodeInvocation{config: fallbackConfig}
	for index := 0; index < len(args); index++ {
		argument := args[index]
		switch {
		case argument == "--config":
			if index+1 >= len(args) {
				return invocation, errors.New("--config 缺少参数")
			}
			value := args[index+1]
			// 空值或紧跟另一个选项都算缺值：不能把它当成文件路径，也不能
			// 悄悄回落到默认配置。
			if strings.TrimSpace(value) == "" || strings.HasPrefix(value, "-") {
				return invocation, errors.New("--config 缺少参数")
			}
			index++
			invocation.config = value
		case strings.HasPrefix(argument, "--config="):
			value := strings.TrimPrefix(argument, "--config=")
			if strings.TrimSpace(value) == "" || strings.HasPrefix(value, "-") {
				return invocation, errors.New("--config 缺少参数")
			}
			invocation.config = value
		case argument == "--json":
			invocation.json = true
		case strings.HasPrefix(argument, "--config") || strings.HasPrefix(argument, "--json"):
			return invocation, fmt.Errorf("未知选项: %s", argument)
		default:
			invocation.args = append(invocation.args, argument)
		}
	}
	return invocation, nil
}

// ── node status ─────────────────────────────────────────────────

func (a *app) runNodeStatus(config string, args []string) int {
	if len(args) == 1 && (args[0] == "-h" || args[0] == "--help") {
		a.printNodeHelp()
		return 0
	}
	if len(args) != 0 {
		return a.usageError("用法: neubox node status [--config PATH]")
	}
	nodes := a.nodeConfigOrDefault()
	nodes.workerConfig = config

	installed := a.installedNodePackage()
	maintenance, maintenanceDetail := a.nodeMaintenanceState(nodes)
	installedPort := a.localWorkerPort(nodes.workerConfig)
	health := a.localWorkerHealth(installedPort)

	if a.jsonOutput {
		_ = printJSONValue(a.out, map[string]any{
			"mode":               "local",
			"daemon":             fileState(nodes.daemon),
			"worker_config":      fileState(nodes.workerConfig),
			"service":            a.nodeServiceState(),
			"maintenance":        maintenance,
			"maintenance_detail": maintenanceDetail,
			"installed":          installed,
			"local_worker_port":  installedPort,
			"health":             health,
		})
		return 0
	}
	printFields(a.out,
		outputField{"mode", "local（只管理本机）"},
		outputField{"daemon", fileState(nodes.daemon)},
		outputField{"worker-config", fileState(nodes.workerConfig)},
		outputField{"service", a.nodeServiceState()},
		outputField{"maintenance", maintenance},
		outputField{"installed", installed},
		outputField{"local-worker-port", strconv.Itoa(installedPort)},
		outputField{"health", health},
	)
	return 0
}

var portSetting = regexp.MustCompile(`(?m)^\s*NEU_BOX_PORT\s*=\s*["']?([0-9]+)["']?\s*(?:#.*)?$`)

// localWorkerPort 从本机 worker.env 读端口；缺失或非法时用 Worker 默认值。
// 这里只读文件，不解析 NEU_BOX_URL —— 节点健康检查永远指向本机。
func (a *app) localWorkerPort(configPath string) int {
	if a.readFile != nil {
		if raw, err := a.readFile(configPath); err == nil {
			for _, match := range portSetting.FindAllStringSubmatch(string(raw), -1) {
				port, err := strconv.Atoi(match[1])
				if err == nil && port > 0 && port <= 65535 {
					return port
				}
			}
		}
	}
	return defaultWorkerPort
}

const defaultWorkerPort = 59075

// localWorkerHealth 用独立的 loopback 客户端查询本机 Worker。
func (a *app) localWorkerHealth(port int) string {
	client := a.localWorkerClient(port)
	status, raw, err := client.Request("GET", "/healthz", nil, nil)
	if err != nil {
		return "unreachable（" + err.Error() + "）"
	}
	summary := "HTTP " + strconv.Itoa(status)
	var payload map[string]any
	if err := api.DecodeJSON(raw, &payload); err != nil {
		return summary
	}
	for _, marker := range []string{"role", "api_version", "schema_version", "version"} {
		if value, ok := payload[marker]; ok {
			summary += ", " + marker + " " + fmt.Sprint(value)
		}
	}
	return summary
}

func (a *app) localWorkerClient(port int) *api.Client {
	if a.nodeWorkerClient != nil {
		return a.nodeWorkerClient
	}
	return api.NewClient(fmt.Sprintf("http://127.0.0.1:%d", port))
}

// ── 维护动作转发 ────────────────────────────────────────────────

// runNodeMaintenance 把维护动作转发给本机 daemon 的隐藏维护模式。
func (a *app) runNodeMaintenance(config string, action string, args []string) int {
	if a.jsonOutput {
		// 维护动作的输出来自子进程（人类可读）；这里没有实现机器可读协议，
		// 明确拒绝而不是产出伪 JSON。
		return a.usageError(
			"node " + action + " 暂不支持 --json；用 neubox node status --json 查看本机状态",
		)
	}
	nodes := a.nodeConfigOrDefault()
	nodes.workerConfig = config
	if problem := a.requireNodeComponentForAction(nodes.daemon, action); problem != "" {
		a.printError("node_component_missing", problem)
		return 1
	}
	argv := buildMaintenanceCommand(nodes, action, args)
	return a.runNodeMaintenanceCommand(argv, action)
}

// buildMaintenanceCommand 组装维护调用；--config 已由 parseNodeArguments 提到
// 维护模式之前，动作自己的参数原样跟在动作后。
func buildMaintenanceCommand(nodes nodeConfig, action string, args []string) []string {
	argv := []string{nodes.daemon}
	if nodes.workerConfig != "" {
		argv = append(argv, "--config", nodes.workerConfig)
	}
	argv = append(argv, maintenanceToken, action)
	return append(argv, args...)
}

// runNodeMaintenanceCommand 执行维护子进程，原样保留参数、环境、TTY、退出码。
func (a *app) runNodeMaintenanceCommand(argv []string, action string) int {
	code, err := a.runFn(argv[0], argv, a.nodeChildEnvironment(action))
	if err != nil {
		a.printError("node_command_failed", err.Error())
		return 1
	}
	return code
}

func (a *app) nodeChildEnvironment(action string) []string {
	environment := []string{}
	if a.environ != nil {
		environment = a.environ()
	}
	extra := []string{
		"NEU_BOX_NODE_ACTION=" + action,
		"NEU_BOX_USER=" + a.config.username,
	}
	return append(environment, extra...)
}

// writeActions 是需要 root 的动作：客户端不自动提权，只给出明确提示。
var writeActions = map[string]bool{
	"setup": true, "pause": true, "resume": true, "db": true,
	"sandbox": true, "test": true,
}

func (a *app) isRoot() bool {
	return a.geteuid != nil && a.geteuid() == 0
}

// requireNodeComponentForAction 检查本机组件与权限；不做任何提权。
func (a *app) requireNodeComponentForAction(daemon string, action string) string {
	if problem := requireNodeComponent(daemon); problem != "" {
		return problem
	}
	if writeActions[action] && !a.isRoot() {
		return fmt.Sprintf(
			"neubox node %s 需要 root：请用 sudo neubox node %s 运行（客户端不会自动提权）",
			action, action,
		)
	}
	return ""
}

func requireNodeComponent(path string) string {
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Sprintf(
			"本机没有安装节点组件：找不到 %s。请先用 dnf install 安装与当前架构匹配的 neuboxd RPM",
			path,
		)
	}
	if info.IsDir() || info.Mode()&0o111 == 0 {
		return fmt.Sprintf("节点组件不可执行：%s", path)
	}
	return ""
}

func fileState(path string) string {
	info, err := os.Stat(path)
	if err != nil {
		return path + "（缺失）"
	}
	if info.IsDir() {
		return path + "（目录）"
	}
	return path
}

func (a *app) nodeServiceState() string {
	systemctl, err := a.lookPath("systemctl")
	if err != nil {
		return "unknown（缺少 systemctl）"
	}
	raw, err := a.outputFn(systemctl, "is-active", nodeService)
	state := strings.TrimSpace(string(raw))
	if state == "" {
		return "unknown"
	}
	return state
}

// nodeMaintenanceState 用**捕获输出的**只读探测判断本机 daemon 是否支持内嵌
// 维护模式。不能用会写 stdout 的执行路径，否则 node status --json 会被污染。
func (a *app) nodeMaintenanceState(nodes nodeConfig) (string, string) {
	if requireNodeComponent(nodes.daemon) != "" {
		return "unavailable", "未安装 neuboxd"
	}
	probe := a.probeFn
	if probe == nil {
		probe = a.outputFn
	}
	raw, err := probe(
		nodes.daemon, maintenanceToken, "self-check", "--json",
	)
	if err == nil {
		var payload map[string]any
		if api.DecodeJSON(raw, &payload) == nil &&
			payload["maintenance_mode"] == "embedded" {
			return "embedded", "neubox node"
		}
	}
	if legacy := firstExecutable(nodes.legacyControl); legacy != "" {
		return "legacy", legacy
	}
	return "unsupported", "请升级 neuboxd"
}

func firstExecutable(candidates []string) string {
	for _, candidate := range candidates {
		info, err := os.Stat(candidate)
		if err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
			return candidate
		}
	}
	return ""
}

// ── rpm 查询 ───────────────────────────────────────────────────

// nodePackage 是 rpm 数据库里的一个包标识。
type nodePackage struct {
	name    string
	version string
	release string
	arch    string
}

func (pkg nodePackage) nvr() string {
	return pkg.name + "-" + pkg.version + "-" + pkg.release
}

func (pkg nodePackage) String() string {
	rendered := pkg.nvr()
	if pkg.arch != "" {
		rendered += "." + pkg.arch
	}
	return rendered
}

const nodeRPMQueryFormat = "%{NAME}\t%{VERSION}\t%{RELEASE}\t%{ARCH}"

func (a *app) nodeRPM() (string, error) {
	rpm, err := a.lookPath("rpm")
	if err != nil {
		return "", errors.New("本机缺少 rpm 命令，无法校验安装结果")
	}
	return rpm, nil
}

func (a *app) packageQuery(rpm string, args ...string) (nodePackage, error) {
	raw, err := a.outputFn(rpm, args...)
	if err != nil {
		return nodePackage{}, err
	}
	fields := strings.Split(strings.TrimSpace(string(raw)), "\t")
	if len(fields) < 4 {
		return nodePackage{}, fmt.Errorf("无法解析 rpm 输出: %q", strings.TrimSpace(string(raw)))
	}
	return nodePackage{
		name:    fields[0],
		version: fields[1],
		release: fields[2],
		arch:    fields[3],
	}, nil
}

// installedNodePackage 读已安装的 neuboxd；未安装时返回明确的文字而不是空串。
func (a *app) installedNodePackage() string {
	rpm, err := a.nodeRPM()
	if err != nil {
		return "unknown（" + err.Error() + "）"
	}
	pkg, err := a.packageQuery(rpm, "-q", "--queryformat", nodeRPMQueryFormat, "neuboxd")
	if err != nil {
		return "未安装"
	}
	return pkg.String()
}

func (a *app) installedNode(rpm string) (nodePackage, bool) {
	pkg, err := a.packageQuery(rpm, "-q", "--queryformat", nodeRPMQueryFormat, "neuboxd")
	if err != nil {
		return nodePackage{}, false
	}
	return pkg, true
}

func (a *app) packageFile(rpm string, path string) (nodePackage, error) {
	pkg, err := a.packageQuery(rpm, "-qp", "--queryformat", nodeRPMQueryFormat, path)
	if err != nil {
		return nodePackage{}, fmt.Errorf("无法读取安装包信息（不是有效的 RPM？）: %w", err)
	}
	return pkg, nil
}

// ── node update ────────────────────────────────────────────────

type nodeUpdateOptions struct {
	packagePath string
	timeout     int
	skipPause   bool
	help        bool
}

func parseNodeUpdateOptions(args []string) (nodeUpdateOptions, error) {
	options := nodeUpdateOptions{timeout: 60}
	positionals := make([]string, 0, 1)
	for index := 0; index < len(args); index++ {
		argument := args[index]
		switch {
		case argument == "-h" || argument == "--help":
			options.help = true
		case argument == "--skip-pause":
			options.skipPause = true
		case argument == "--timeout":
			if index+1 >= len(args) {
				return options, errors.New("--timeout 缺少参数")
			}
			index++
			value, err := positiveInteger("--timeout", args[index])
			if err != nil {
				return options, err
			}
			options.timeout = value
		case strings.HasPrefix(argument, "--timeout="):
			value, err := positiveInteger("--timeout", strings.TrimPrefix(argument, "--timeout="))
			if err != nil {
				return options, err
			}
			options.timeout = value
		case strings.HasPrefix(argument, "-"):
			return options, fmt.Errorf("未知选项: %s", argument)
		default:
			positionals = append(positionals, argument)
		}
	}
	if options.help {
		return options, nil
	}
	if len(positionals) != 1 {
		return options, errors.New("用法: neubox node update [--timeout N] [--skip-pause] <package.rpm>")
	}
	options.packagePath = positionals[0]
	return options, nil
}

// runNodeUpdate 编排一次日常更新：暂停旧 Worker → 安装或重装本地包 →
// 用新程序的维护模式 setup 并做健康检查。
//
// 升级期间会替换 PyInstaller onedir 目录，所以暂停用的 Python 子进程必须先
// 退出：这里所有步骤都是同步的前台子进程，安装动作在 pause 之后才开始。
func (a *app) runNodeUpdate(config string, args []string) int {
	if a.jsonOutput {
		return a.usageError(
			"node update 暂不支持 --json；执行过程是面向人的装机输出",
		)
	}
	nodes := a.nodeConfigOrDefault()
	nodes.workerConfig = config

	options, err := parseNodeUpdateOptions(args)
	if err != nil {
		return a.usageError(err.Error())
	}
	if options.help {
		a.printNodeHelp()
		return 0
	}
	if !a.isRoot() {
		a.printError("permission_required",
			"neubox node update 需要 root：请用 sudo neubox node update <package.rpm>")
		return 1
	}

	// 先做完全不改状态的预检：包、架构、包管理器、节点组件。缺少任何一项都
	// 在停服之前失败，避免白白停掉 Worker。
	path, err := filepath.Abs(options.packagePath)
	if err != nil {
		return a.usageError("安装包路径无效: " + options.packagePath)
	}
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		a.printError("package_missing", "找不到安装包: "+path)
		return 1
	}
	if !strings.HasSuffix(strings.ToLower(path), ".rpm") {
		a.printError("package_invalid", "安装包必须是 .rpm 文件: "+path)
		return 1
	}
	dnf, err := a.lookPath("dnf")
	if err != nil {
		a.printError("package_manager_missing", "本机缺少 dnf，无法安装 RPM（尚未停服）")
		return 1
	}
	if problem := requireNodeComponent(nodes.daemon); problem != "" {
		a.printError("node_component_missing", problem+"（尚未停服）")
		return 1
	}
	rpm, err := a.nodeRPM()
	if err != nil {
		a.printError("node_component_missing", err.Error()+"（尚未停服）")
		return 1
	}
	target, err := a.packageFile(rpm, path)
	if err != nil {
		a.printError("package_invalid", err.Error())
		return 1
	}
	if target.name != "neuboxd" {
		a.printError("package_invalid", fmt.Sprintf(
			"安装包是 %s，不是 neuboxd；neubox 只安装节点组件包", target.name,
		))
		return 1
	}
	if expected := rpmArchitecture(); expected != "" && target.arch != "" && target.arch != expected {
		a.printError("package_arch_mismatch", fmt.Sprintf(
			"安装包架构 %s 与本机 %s 不一致", target.arch, expected,
		))
		return 1
	}

	maintenance, _ := a.nodeMaintenanceState(nodes)
	current, installed := a.installedNode(rpm)
	action := "install"
	if installed && current.name == target.name && current.nvr() == target.nvr() {
		// 同一个包再次安装时，dnf install 会当成"无需操作"直接成功返回；
		// 只有 reinstall 才真的替换文件。
		action = "reinstall"
	}

	printFields(a.out,
		outputField{"package", target.String()},
		outputField{"installed", installedNodeDescription(current, installed)},
		outputField{"action", action},
	)

	if installed && !options.skipPause {
		if code := a.pauseNodeForUpdate(nodes, maintenance); code != 0 {
			a.printError("node_pause_failed", "暂停旧 Worker 失败，已中止更新")
			return code
		}
	} else if !installed {
		printFields(a.out, outputField{"pause", "跳过：本机尚未安装 neuboxd"})
	} else {
		printFields(a.out, outputField{"pause", "已按 --skip-pause 跳过"})
	}

	if code := a.installNodePackage(dnf, action, path); code != 0 {
		return code
	}
	if code := a.verifyNodePackage(rpm, target); code != 0 {
		return code
	}

	if problem := requireNodeComponent(nodes.daemon); problem != "" {
		a.printError("node_component_missing", "安装后仍无法使用节点组件："+problem)
		return 1
	}
	setupArgs := []string{"--timeout", strconv.Itoa(options.timeout)}
	argv := buildMaintenanceCommand(nodes, "setup", setupArgs)
	code, err := a.runFn(argv[0], argv, a.nodeChildEnvironment("setup"))
	if err != nil {
		a.printError("node_command_failed", err.Error())
		return 1
	}
	if code != 0 {
		if code == 2 {
			// setup 以 2 表示"已经装好但还没就绪"：Docker 配置需要重启
			// 才能生效，Worker 仍保持暂停。不能当成升级成功报 0。
			a.printError("node_setup_incomplete",
				"新版 setup 已完成迁移和启动，但 Docker 配置需要重启 Docker 才生效，"+
					"Worker 保持暂停；重启 Docker 后执行 neubox node resume")
			return 2
		}
		a.printError("node_setup_failed", fmt.Sprintf(
			"新版 setup 未成功（退出码 %d），Worker 保持暂停；修复后执行 neubox node setup", code,
		))
		return code
	}
	printFields(a.out, outputField{"updated", target.String()})
	return 0
}

func installedNodeDescription(pkg nodePackage, installed bool) string {
	if !installed {
		return "未安装"
	}
	return pkg.String()
}

// pauseNodeForUpdate 先看只读能力探测的结果，只在旧版确实不支持内嵌维护时
// 才用旧私有 neuboxctl。真正的 pause 失败（超时、取消、权限）直接保留退出码，
// 不做 fallback —— 重试只会让一次失败变成两次失败。
func (a *app) pauseNodeForUpdate(nodes nodeConfig, maintenance string) int {
	if maintenance != "legacy" {
		argv := buildMaintenanceCommand(nodes, "pause", nil)
		return a.runNodeMaintenanceCommand(argv, "pause")
	}
	legacy := firstExecutable(nodes.legacyControl)
	if legacy == "" {
		a.printError("node_pause_failed",
			"本机 daemon 不支持内嵌维护模式，也找不到旧版 neuboxctl；"+
				"请先手工停掉 Worker 再重试，或用 --skip-pause")
		return 1
	}
	printFields(a.out, outputField{"pause", "使用旧版兼容入口 " + legacy})
	argv := []string{legacy, "--config", nodes.workerConfig, "pause"}
	return a.runNodeMaintenanceCommand(argv, "pause")
}

func (a *app) installNodePackage(dnf string, action string, path string) int {
	argv := []string{dnf, action, "-y", path}
	printFields(a.out, outputField{"install", "dnf " + action + " " + path})
	code, err := a.runFn(argv[0], argv, a.nodeChildEnvironment("update"))
	if err != nil {
		a.printError("package_install_failed", err.Error())
		return 1
	}
	if code != 0 {
		a.printError("package_install_failed", fmt.Sprintf(
			"dnf %s 退出码 %d；未能确认升级结果", action, code,
		))
		return code
	}
	return 0
}

// verifyNodePackage 用 rpm 数据库确认装上的正是用户指定的包：包管理器可能
// 因为依赖问题"成功返回却什么都没做"，这里以查询结果为准。
func (a *app) verifyNodePackage(rpm string, target nodePackage) int {
	current, installed := a.installedNode(rpm)
	if !installed {
		a.printError("package_verify_failed", "安装后查不到已安装的 neuboxd")
		return 1
	}
	if current.nvr() != target.nvr() || (target.arch != "" && current.arch != target.arch) {
		a.printError("package_verify_failed", fmt.Sprintf(
			"安装后仍是 %s，期望 %s", current.String(), target.String(),
		))
		return 1
	}
	printFields(a.out, outputField{"verified", current.String()})
	return 0
}

func rpmArchitecture() string {
	switch runtime.GOARCH {
	case "amd64":
		return "x86_64"
	case "arm64":
		return "aarch64"
	default:
		return ""
	}
}
