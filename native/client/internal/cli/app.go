package cli

import (
	"io"
	"os"
	"os/user"
	"strconv"
	"strings"

	"github.com/neusbox/neu_box/native/client/internal/api"
)

var version = "dev"

const defaultWorkerURL = "http://127.0.0.1:59075"

type config struct {
	workerURL string
	username  string
}

type app struct {
	config          config
	in              io.Reader
	out             io.Writer
	errOut          io.Writer
	jsonOutput      bool
	acquiredSandbox string
	worker          *api.Client
	getPID          func() int
	getPPID         func() int
	geteuid         func() int
	getenv          func(string) string
	getwd           func() (string, error)
	environ         func() []string
	insideContainer func() bool
	readFile        func(string) ([]byte, error)
	lookPath        LookPathFn
	execFn          ExecFn
	outputFn        OutputFn
	// probeFn 与 outputFn 相同，但丢弃子进程 stderr：只读能力探测不能把旧
	// daemon 的用法报错漏到 node status 的输出里。
	probeFn          OutputFn
	runFn            RunFn
	startFn          StartFn
	node             *nodeConfig
	nodeWorkerClient *api.Client
}

// Run executes one CLI invocation and returns its process exit code.
func Run(args []string, out, errOut io.Writer) int {
	return newApp(out, errOut).run(args)
}

func newApp(out, errOut io.Writer) *app {
	cfg := configFromEnvironment()
	return &app{
		config:          cfg,
		in:              os.Stdin,
		out:             out,
		errOut:          errOut,
		worker:          api.NewClient(cfg.workerURL),
		getPID:          os.Getpid,
		getPPID:         os.Getppid,
		geteuid:         os.Geteuid,
		getenv:          os.Getenv,
		getwd:           os.Getwd,
		environ:         os.Environ,
		insideContainer: runningInsideContainer,
		readFile:        os.ReadFile,
		lookPath:        defaultLookPath,
		execFn:          defaultExec,
		outputFn:        defaultOutput,
		probeFn:         defaultProbe,
		runFn:           defaultRun,
		startFn:         defaultStart,
	}
}

func configFromEnvironment() config {
	uid := os.Getuid()
	workerURL := strings.TrimRight(strings.TrimSpace(os.Getenv("NEU_BOX_URL")), "/")
	if workerURL == "" {
		workerURL = defaultWorkerURL
	}
	return config{
		workerURL: workerURL,
		username:  currentUsername(uid),
	}
}

func currentUsername(uid int) string {
	for _, name := range []string{"NEU_BOX_USER", "USER", "LOGNAME"} {
		if value := strings.TrimSpace(os.Getenv(name)); value != "" {
			return value
		}
	}
	if current, err := user.Current(); err == nil {
		if value := strings.TrimSpace(current.Username); value != "" {
			return value
		}
	}
	return strconv.Itoa(uid)
}

func runningInsideContainer() bool {
	for _, path := range []string{"/.dockerenv", "/run/.containerenv"} {
		if _, err := os.Stat(path); err == nil {
			return true
		}
	}
	return false
}

func (a *app) run(args []string) int {
	args, a.jsonOutput = extractJSONOption(args)
	if len(args) == 0 {
		a.printHelp()
		return 0
	}
	if len(args) == 2 && (args[1] == "-h" || args[1] == "--help") {
		// 子命令自己的帮助优先：`neubox node --help` 不能打印根帮助。
		if args[0] == "node" || args[0] == "n" {
			a.printNodeHelp()
			return 0
		}
		a.printHelp()
		return 0
	}
	if len(args) > 2 && (args[1] == "-h" || args[1] == "--help") {
		a.printHelp()
		return 0
	}

	switch args[0] {
	case "help", "-h", "--help":
		if len(args) == 2 && args[1] == "docker" {
			a.printHelp()
			return 0
		}
		if len(args) == 3 && args[1] == "docker" && args[2] == "verbose" {
			a.printVerboseHelp()
			return 0
		}
		if len(args) == 2 && args[1] == "verbose" {
			a.printVerboseHelp()
			return 0
		}
		if len(args) == 2 && args[1] == "node" {
			a.printNodeHelp()
			return 0
		}
		if len(args) != 1 {
			return a.usageError("用法: neubox help [verbose]")
		}
		a.printHelp()
		return 0
	case "version", "-v", "--version":
		if a.jsonOutput {
			_ = printJSONValue(a.out, map[string]any{
				"version":      version,
				"api_version":  requiredAPIVersion,
				"capabilities": clientCapabilities,
			})
		} else {
			printFields(a.out, outputField{"version", version})
		}
		return 0
	case "acquire", "a":
		return a.runAcquire(args[1:])
	case "shell":
		return a.runShell(args[1:])
	case "submit", "sub":
		return a.runSubmit(args[1:])
	case "release", "r":
		return a.runRelease(args[1:])
	case "list", "ls":
		return a.runList(args[1:])
	case "status", "st":
		return a.runStatus(args[1:])
	case "check", "ck":
		return a.runCheck(args[1:])
	case "node":
		return a.runNode(args[1:])
	case "docker", "dk":
		return a.runDocker(args[1:])
	case "join", "j":
		return a.runJoin(args[1:])
	case "cancel", "c":
		return a.runCancel(args[1:])
	case "tasks", "t":
		return a.runTasks(args[1:])
	case "result", "res", "log", "l":
		return a.runResult(args[1:])
	case "wait", "w":
		return a.runWait(args[1:])
	default:
		if a.jsonOutput {
			a.printError("unknown_command", "未知命令: "+args[0])
		} else {
			printFields(a.errOut, outputField{"error", "未知命令: " + args[0]}, outputField{"hint", "neubox help"})
		}
		return 2
	}
}

func extractJSONOption(args []string) ([]string, bool) {
	if len(args) > 0 && args[0] == "--json" {
		return args[1:], true
	}
	if len(args) > 1 && args[1] == "--json" {
		filtered := append([]string{args[0]}, args[2:]...)
		return filtered, true
	}
	return args, false
}
