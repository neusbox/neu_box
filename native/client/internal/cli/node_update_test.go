package cli

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/neusbox/neu_box/native/client/internal/api"
)

// 这些用例覆盖 `neubox node update` 的编排与失败语义。本机组件、rpm 数据库和
// dnf 全部是替身：用例只断言子进程序列与退出码，不执行任何真实管理员动作。

// NVR 按本机架构生成；架构不匹配是另一条被单独覆盖的失败路径。
var (
	targetNVR = "neuboxd\t0.6.0\t20250101T000000Z\t" + rpmArchitecture() + "\n"
	sameNVR   = "neuboxd\t0.5.0\t1\t" + rpmArchitecture() + "\n"
	// 架构故意与本机不同，用来验"错误架构仍然失败"。
	foreignNVR = "neuboxd\t0.6.0\t20250101T000000Z\t" + foreignArchitecture() + "\n"
	// 与包内 NVR 完全相同：只有 reinstall 才会真的替换文件。
	sameAsTarget = targetNVR
)

func foreignArchitecture() string {
	if rpmArchitecture() == "x86_64" {
		return "aarch64"
	}
	return "x86_64"
}

// rpmDatabase 是 rpm 查询的替身：区分"安装包文件"与"已安装包"。
type rpmDatabase struct {
	packageFile string // -qp 的输出
	installed   string // -q 的输出，空表示未安装
	// silentNoop 模拟包管理器返回 0 但什么都没换（同 NVR 却没用 reinstall）。
	silentNoop bool
	dnfSeen    bool
}

func (database *rpmDatabase) output(installedAfterInstall bool) OutputFn {
	return func(_ string, args ...string) ([]byte, error) {
		key := strings.Join(args, " ")
		switch {
		case strings.HasPrefix(key, "-qp --queryformat"):
			if database.packageFile == "" {
				return nil, errNoPackage
			}
			return []byte(database.packageFile), nil
		case strings.HasPrefix(key, "-q --queryformat"):
			value := database.installed
			if database.dnfSeen && installedAfterInstall && !database.silentNoop {
				value = database.packageFile
			}
			if value == "" {
				return nil, errNoPackage
			}
			return []byte(value), nil
		}
		return nil, errNoPackage
	}
}

type nodeError string

func (err nodeError) Error() string { return string(err) }

const errNoPackage = nodeError("package neuboxd is not installed")

type updateFixture struct {
	fake        *fakeNode
	application *app
	out         *bytes.Buffer
	errOut      *bytes.Buffer
	packagePath string
	database    *rpmDatabase
}

func newUpdateFixture(t *testing.T, installed string) *updateFixture {
	t.Helper()
	directory := t.TempDir()
	fake := newFakeNode(t)
	path := filepath.Join(directory, "neuboxd-0.6.0-20250101T000000Z."+rpmArchitecture()+".rpm")
	if err := os.WriteFile(path, []byte("rpm placeholder"), 0o644); err != nil {
		t.Fatal(err)
	}
	database := &rpmDatabase{packageFile: targetNVR, installed: installed}
	application, out, errOut := nodeApplication(t, fake, nil)
	// dnf 真的跑过之后，已安装包才会变成新包（失败用例由 codes 拦住）。
	original := fake.run
	fake.run = func(p string, argv []string, env []string) (int, error) {
		code, err := original(p, argv, env)
		if err == nil && code == 0 && strings.Contains(strings.Join(argv, " "), "dnf ") {
			database.dnfSeen = true
		}
		return code, err
	}
	application.runFn = fake.run
	// rpm 查询走数据库替身；维护能力探测走 fake 的 self-check 答案。
	rpmOutput := database.output(true)
	dispatcher := func(path string, args ...string) ([]byte, error) {
		if strings.Contains(strings.Join(args, " "), "__node_maintenance__") {
			if fake.selfCheck == "" {
				return nil, errors.New("unknown command")
			}
			return []byte(fake.selfCheck), nil
		}
		return rpmOutput(path, args...)
	}
	application.outputFn = dispatcher
	application.probeFn = dispatcher
	return &updateFixture{
		fake: fake, application: application, out: out, errOut: errOut,
		packagePath: path, database: database,
	}
}

// 同 NVR 再装必须用 reinstall：dnf install 会当作"无需操作"直接成功返回。
func TestNodeUpdateReinstallsSameNVRAndUsesNewMaintenanceMode(t *testing.T) {
	fixture := newUpdateFixture(t, sameAsTarget)

	if code := fixture.application.run([]string{"node", "update", fixture.packagePath}); code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, fixture.errOut.String())
	}
	joined := fixture.fake.joined()
	if len(joined) != 3 {
		t.Fatalf("子进程序列=%v，期望 pause → dnf → setup 三步", joined)
	}
	if !strings.Contains(joined[0], "__node_maintenance__ pause") {
		t.Fatalf("第一步必须暂停旧 Worker: %s", joined[0])
	}
	if !strings.Contains(joined[1], "dnf reinstall -y "+fixture.packagePath) {
		t.Fatalf("同 NVR 应 reinstall: %s", joined[1])
	}
	if !strings.Contains(joined[2], "__node_maintenance__ setup") {
		t.Fatalf("装完后必须用新程序 setup: %s", joined[2])
	}
	if !strings.Contains(joined[2], "--timeout 60") {
		t.Fatalf("setup 应带默认超时: %s", joined[2])
	}
	if !strings.Contains(fixture.out.String(), "verified") {
		t.Fatalf("缺少安装校验输出: %s", fixture.out.String())
	}
}

func TestNodeUpdateInstallsNewNVRWithoutPauseOnFreshNode(t *testing.T) {
	fixture := newUpdateFixture(t, "")

	if code := fixture.application.run([]string{"node", "update", fixture.packagePath}); code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, fixture.errOut.String())
	}
	joined := fixture.fake.joined()
	if strings.Contains(strings.Join(joined, "\n"), "__node_maintenance__ pause") {
		t.Fatalf("未安装时不应调用 pause: %v", joined)
	}
	if !strings.Contains(joined[0], "dnf install -y "+fixture.packagePath) {
		t.Fatalf("首次安装应用 install: %s", joined[0])
	}
	if !strings.Contains(fixture.out.String(), "跳过") {
		t.Fatalf("应说明跳过暂停的原因: %s", fixture.out.String())
	}
}

// 不同 NVR 直接装本地包即可，不需要自己比较版本：跨版本升级、降级、
// 换构建号都由 dnf install 处理。
func TestNodeUpdateUsesInstallForDifferentNVR(t *testing.T) {
	fixture := newUpdateFixture(t, sameNVR)
	if code := fixture.application.run([]string{"node", "update", fixture.packagePath}); code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, fixture.errOut.String())
	}
	if !strings.Contains(fixture.fake.joined()[1], "dnf install -y") {
		t.Fatalf("不同 NVR 应用 install: %v", fixture.fake.joined())
	}
}

// 安装后以 rpm 查询为准：包管理器返回 0 但仍是旧版本时不能假报成功。
func TestNodeUpdateFailsWhenInstalledNVRDoesNotMatchPackage(t *testing.T) {
	fixture := newUpdateFixture(t, sameNVR)
	// 包内是不同的 NVR，但包管理器"成功返回却什么都没换"。
	fixture.database.silentNoop = true

	if code := fixture.application.run([]string{"node", "update", fixture.packagePath}); code != 1 {
		t.Fatalf("exit=%d，期望失败", code)
	}
	if !strings.Contains(fixture.errOut.String(), "安装后仍是") {
		t.Fatalf("缺少校验失败信息: %s", fixture.errOut.String())
	}
	for _, command := range fixture.fake.joined() {
		if strings.Contains(command, "__node_maintenance__ setup") {
			t.Fatalf("未确认安装成功就不应 setup: %v", fixture.fake.joined())
		}
	}
}

func TestNodeUpdateStopsWhenPauseFails(t *testing.T) {
	fixture := newUpdateFixture(t, sameAsTarget)
	fixture.fake.codes = []int{1}

	if code := fixture.application.run([]string{"node", "update", fixture.packagePath}); code != 1 {
		t.Fatalf("exit=%d", code)
	}
	if len(fixture.fake.commands) != 1 {
		t.Fatalf("暂停失败后不应继续安装: %v", fixture.fake.joined())
	}
	if !strings.Contains(fixture.errOut.String(), "暂停旧 Worker 失败") {
		t.Fatalf("缺少中止原因: %s", fixture.errOut.String())
	}
}

func TestNodeUpdateReportsInstallFailureAndSkipsSetup(t *testing.T) {
	fixture := newUpdateFixture(t, sameAsTarget)
	fixture.fake.codes = []int{0, 1}

	if code := fixture.application.run([]string{"node", "update", fixture.packagePath}); code != 1 {
		t.Fatalf("exit=%d", code)
	}
	if !strings.Contains(fixture.errOut.String(), "dnf reinstall 退出码 1") {
		t.Fatalf("缺少安装失败信息: %s", fixture.errOut.String())
	}
	for _, command := range fixture.fake.joined() {
		if strings.Contains(command, "__node_maintenance__ setup") {
			t.Fatalf("安装失败后不应 setup: %v", fixture.fake.joined())
		}
	}
}

func TestNodeUpdateReportsSetupFailureWithoutClaimingSuccess(t *testing.T) {
	fixture := newUpdateFixture(t, sameAsTarget)
	fixture.fake.codes = []int{0, 0, 2}

	if code := fixture.application.run([]string{"node", "update", fixture.packagePath}); code != 2 {
		t.Fatalf("exit=%d，期望非 0（不能假报已就绪）", code)
	}
	message := fixture.errOut.String()
	if !strings.Contains(message, "保持暂停") && !strings.Contains(message, "需要重启 Docker") {
		t.Fatalf("缺少未就绪说明: %s", message)
	}
}

// 维护/update 没有机器可读协议：--json 必须被明确拒绝，不能输出伪 JSON。
func TestNodeUpdateRejectsJSONInsteadOfEmittingFakeJSON(t *testing.T) {
	fixture := newUpdateFixture(t, sameAsTarget)
	if code := fixture.application.run(
		[]string{"--json", "node", "update", fixture.packagePath},
	); code != 2 {
		t.Fatalf("exit=%d，期望用法错误 2", code)
	}
	if len(fixture.fake.commands) != 0 {
		t.Fatalf("拒绝时不应执行任何动作: %v", fixture.fake.joined())
	}
}

// Docker 配置需要重启才生效时 setup 返回 2：升级必须报告"未完成"，不能报 0。
func TestNodeUpdateTreatsDeferredDockerRestartAsIncomplete(t *testing.T) {
	fixture := newUpdateFixture(t, sameAsTarget)
	fixture.fake.codes = []int{0, 0, 2}

	code := fixture.application.run([]string{"node", "update", fixture.packagePath})
	if code == 0 {
		t.Fatalf("待重启 Docker 时不能返回 0")
	}
	if !strings.Contains(fixture.errOut.String(), "node resume") {
		t.Fatalf("应提示重启 Docker 后执行 node resume: %s", fixture.errOut.String())
	}
}

// 旧 daemon 不认隐藏维护模式时，只在这一步回退到旧私有 neuboxctl。
func TestNodeUpdatePausesWithLegacyControlOnOldInstall(t *testing.T) {
	fixture := newUpdateFixture(t, sameAsTarget)
	legacy := filepath.Join(filepath.Dir(fixture.fake.daemon), "neuboxctl")
	if err := os.WriteFile(legacy, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	fixture.application.node.legacyControl = []string{legacy}
	// 维护模式探测失败（selfCheck 为空）→ 走旧入口 → 旧入口成功 → 安装 →
	// 校验 → 新 setup。探测是只读捕获调用，不占 runFn 的退出码序列。
	fixture.fake.selfCheck = ""
	fixture.fake.codes = []int{0, 0, 0}

	if code := fixture.application.run([]string{"node", "update", fixture.packagePath}); code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, fixture.errOut.String())
	}
	joined := fixture.fake.joined()
	if len(joined) != 3 {
		t.Fatalf("子进程序列=%v，期望 pause → dnf → setup", joined)
	}
	if !strings.Contains(joined[0], legacy+" --config "+fixture.fake.config+" pause") {
		t.Fatalf("旧安装应用旧私有入口暂停: %v", joined)
	}
	last := joined[len(joined)-1]
	if !strings.Contains(last, fixture.fake.daemon+" --config "+fixture.fake.config+" __node_maintenance__ setup") {
		t.Fatalf("装完必须改用新程序的维护模式: %v", joined)
	}
}

func TestNodeUpdateRejectsWrongPackage(t *testing.T) {
	fixture := newUpdateFixture(t, sameAsTarget)
	fixture.database.packageFile = "neubox-webui\t1.0\t1\t" + rpmArchitecture() + "\n"

	if code := fixture.application.run([]string{"node", "update", fixture.packagePath}); code != 1 {
		t.Fatalf("exit=%d", code)
	}
	if !strings.Contains(fixture.errOut.String(), "不是 neuboxd") {
		t.Fatalf("缺少包名提示: %s", fixture.errOut.String())
	}
	if len(fixture.fake.commands) != 0 {
		t.Fatalf("非法包不应触发任何动作: %v", fixture.fake.joined())
	}
}

func TestNodeUpdateRejectsForeignArchitecture(t *testing.T) {
	fixture := newUpdateFixture(t, sameAsTarget)
	fixture.database.packageFile = foreignNVR

	if code := fixture.application.run([]string{"node", "update", fixture.packagePath}); code != 1 {
		t.Fatalf("exit=%d", code)
	}
	if !strings.Contains(fixture.errOut.String(), "架构") {
		t.Fatalf("缺少架构提示: %s", fixture.errOut.String())
	}
	if len(fixture.fake.commands) != 0 {
		t.Fatalf("架构不符不应执行任何动作: %v", fixture.fake.joined())
	}
}

func TestNodeUpdateRejectsMissingPackageOrBadUsage(t *testing.T) {
	fixture := newUpdateFixture(t, sameAsTarget)
	if code := fixture.application.run([]string{"node", "update", "/nonexistent/neuboxd.rpm"}); code != 1 {
		t.Fatalf("exit=%d", code)
	}
	if !strings.Contains(fixture.errOut.String(), "找不到安装包") {
		t.Fatalf("缺少缺失提示: %s", fixture.errOut.String())
	}
	if code := fixture.application.run([]string{"node", "update"}); code != 2 {
		t.Fatalf("用法错误应为 2，得到 %d", code)
	}
	if code := fixture.application.run([]string{"node", "update", "--bogus", fixture.packagePath}); code != 2 {
		t.Fatalf("未知选项应为 2，得到 %d", code)
	}
	if len(fixture.fake.commands) != 0 {
		t.Fatalf("不应执行任何命令: %v", fixture.fake.joined())
	}
}

// 文档承诺的 --skip-pause 必须真的跳过暂停，但仍然安装并 setup。
func TestNodeUpdateSkipPauseOption(t *testing.T) {
	fixture := newUpdateFixture(t, sameAsTarget)
	if code := fixture.application.run(
		[]string{"node", "update", "--skip-pause", "--timeout", "15", fixture.packagePath},
	); code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, fixture.errOut.String())
	}
	joined := fixture.fake.joined()
	if strings.Contains(joined[0], "__node_maintenance__ pause") {
		t.Fatalf("--skip-pause 不应暂停: %v", joined)
	}
	if !strings.Contains(joined[0], "dnf reinstall") {
		t.Fatalf("仍应安装: %v", joined)
	}
	if !strings.Contains(joined[len(joined)-1], "--timeout 15") {
		t.Fatalf("--timeout 应透传给 setup: %v", joined)
	}
}

// 维护子进程必须在替换 onedir 之前退出：编排是同步的前台子进程序列，
// 安装永远排在暂停之后，且安装期间不会有 Python 维护进程存活。
func TestNodeUpdateSequencesPauseBeforeInstall(t *testing.T) {
	fixture := newUpdateFixture(t, sameAsTarget)
	if code := fixture.application.run([]string{"node", "update", fixture.packagePath}); code != 0 {
		t.Fatalf("exit=%d", code)
	}
	joined := fixture.fake.joined()
	pauseIndex, installIndex := -1, -1
	for index, command := range joined {
		if strings.Contains(command, "__node_maintenance__ pause") {
			pauseIndex = index
		}
		if strings.Contains(command, "dnf ") {
			installIndex = index
		}
	}
	if pauseIndex < 0 || installIndex < 0 || installIndex < pauseIndex {
		t.Fatalf("安装必须排在暂停之后: %v", joined)
	}
	if installIndex != 1 {
		t.Fatalf("安装应紧接暂停之后（中间不放其他维护动作）: %v", joined)
	}
}

// 客户端不会因为本机 Worker 不可达就拒绝执行节点维护。
func TestNodeUpdateDoesNotRequireReachableWorker(t *testing.T) {
	fixture := newUpdateFixture(t, sameAsTarget)
	fixture.application.config.workerURL = "http://127.0.0.1:1"
	fixture.application.worker = api.NewClient("http://127.0.0.1:1")

	if code := fixture.application.run([]string{"node", "update", fixture.packagePath}); code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, fixture.errOut.String())
	}
}

// 真正的 pause 失败必须保留退出码，不再 fallback 重试一次。
func TestNodeUpdateDoesNotFallBackAfterARealPauseFailure(t *testing.T) {
	fixture := newUpdateFixture(t, sameAsTarget)
	legacy := filepath.Join(filepath.Dir(fixture.fake.daemon), "neuboxctl")
	if err := os.WriteFile(legacy, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	fixture.application.node.legacyControl = []string{legacy}
	// 内嵌维护可用，但 pause 以超时退出码 124 失败。
	fixture.fake.codes = []int{124}

	if code := fixture.application.run([]string{"node", "update", fixture.packagePath}); code != 124 {
		t.Fatalf("exit=%d，期望原样保留 124", code)
	}
	joined := fixture.fake.joined()
	if len(joined) != 1 {
		t.Fatalf("失败后不应重试或回退: %v", joined)
	}
	if strings.Contains(joined[0], legacy) {
		t.Fatalf("内嵌维护可用时不该用旧入口: %v", joined)
	}
}

// 缺少 dnf 必须在停服之前失败，不能白白把 Worker 停掉。
func TestNodeUpdatePreflightsToolsBeforePausing(t *testing.T) {
	fixture := newUpdateFixture(t, sameAsTarget)
	fixture.application.lookPath = func(file string) (string, error) {
		if file == "dnf" {
			return "", errors.New("not found")
		}
		if file == "rpm" {
			return "/usr/bin/rpm", nil
		}
		return "/usr/bin/" + file, nil
	}

	if code := fixture.application.run([]string{"node", "update", fixture.packagePath}); code != 1 {
		t.Fatalf("exit=%d", code)
	}
	if len(fixture.fake.commands) != 0 {
		t.Fatalf("缺 dnf 时不应停服或执行动作: %v", fixture.fake.joined())
	}
	if !strings.Contains(fixture.errOut.String(), "尚未停服") {
		t.Fatalf("应说明尚未停服: %s", fixture.errOut.String())
	}
}

// 非 root 不允许 update，也不能自动提权。
func TestNodeUpdateRequiresRootWithoutEscalating(t *testing.T) {
	fixture := newUpdateFixture(t, sameAsTarget)
	fixture.application.geteuid = func() int { return 1000 }

	if code := fixture.application.run([]string{"node", "update", fixture.packagePath}); code != 1 {
		t.Fatalf("exit=%d", code)
	}
	if len(fixture.fake.commands) != 0 {
		t.Fatalf("不应执行任何动作: %v", fixture.fake.joined())
	}
	if !strings.Contains(fixture.errOut.String(), "sudo neubox node update") {
		t.Fatalf("缺少 sudo 提示: %s", fixture.errOut.String())
	}
}
