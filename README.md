<p align="center">
  <img src="docs/neu_box.png" alt="Neu Box Logo" width="168">
</p>

<h1 align="center">Neu Box</h1>

<p align="center">
  面向 Linux 异构计算节点的轻量级设备资源仲裁、沙盒隔离与任务执行系统
</p>

<p align="center">
  <img alt="Platform" src="https://img.shields.io/badge/platform-Linux-2d333b">
  <img alt="Python" src="https://img.shields.io/badge/Python-3.11%2B-3776ab">
  <img alt="Worker API" src="https://img.shields.io/badge/Worker%20API-v2-50d1b2">
  <a href="https://github.com/neusbox/neu_box/releases"><img alt="Releases" src="https://img.shields.io/github/v/release/neusbox/neu_box?display_name=tag&sort=semver"></a>
</p>

Neu Box 为 GPU、NPU 等异构设备节点提供统一的资源入口。它将设备分配、
cgroup v2 进程隔离、eBPF 访问控制、异步任务队列和发布运维组合为一个节点侧
Worker，同时提供 WebUI、命令行客户端和面向 Agent 的标准 HTTP 使用方式。

本仓库同时维护 Worker、Go 客户端和 OCI runtime；WebUI 独立维护。

## 核心能力

| 能力 | 说明 |
|---|---|
| 终端沙盒 | 把宿主机终端进程迁入 cgroup 独占设备；容器不搬迁，按 mount namespace 登记归属、借用所在沙盒的授权 |
| 命令任务 | 异步提交、优先级排队、自动分配资源、隔离执行并持久化任务日志 |
| 设备仲裁 | 综合 Neu Box 分配记录与驱动侧外部占用信息，避免把忙碌设备重复分配 |
| 内核访问控制 | 通过 cgroup v2 与 eBPF 限制未获授权进程后续打开已预留设备 |
| RPM 生命周期 | 使用架构相关 RPM 管理程序文件，以显式数据库迁移和健康检查完成部署 |
| Agent 接入 | Worker API v2 可直接通过 `curl` 使用；`neubox` 提供确定性的命令行接口 |

## 系统架构

```mermaid
flowchart LR
    Browser[浏览器] --> WebUI[Neu Box WebUI<br/>:25565]
    WebUI --> Worker[Neu Box Worker API<br/>:59075]
    CLI[neubox CLI] --> Worker
    Agent[Agent / curl] --> Worker
    Worker --> Queue[任务队列与日志]
    Worker --> Sandbox[cgroup v2 / eBPF 沙盒]
    Sandbox --> Device[GPU / NPU 设备]
```

Neu Box 由本仓库和 WebUI 仓库组成：

| 仓库 | 职责 | 部署方式 |
|---|---|---|
| **[neu_box](https://github.com/neusbox/neu_box)** | Worker、设备沙盒、`neubox` 客户端、OCI runtime 与聚合测试 | 单个 `neuboxd` RPM |
| **[neu_box_webui](https://github.com/neusbox/neu_box_webui)** | 节点池、任务转发、实验记录与 Web 界面 | Python 3.11+ 源码运行 |

本仓库通过 `thirds/webui` submodule 固定已验证的 WebUI 提交。

## 快速开始

### 环境要求

- Linux `x86_64` 或 `aarch64`，内核 5.11+，使用 systemd 与 cgroup v2
- 内核提供 `/sys/kernel/btf/vmlinux`（通常需要启用 `CONFIG_DEBUG_INFO_BTF=y`），供
  BPF CO-RE 读取当前任务和 mount namespace
- root 或可用的 `sudo`（安装、设备隔离与服务管理需要）
- `/bin/bash`（安装后的管理 CLI 使用；native sandbox 直接调用 libbpf）
- 对应厂商的设备驱动和状态工具，例如 `nvidia-smi` 或 `npu-smi`
- Docker 仅在需要容器执行目标时需要

### 安装节点组件

从 [GitHub Releases](https://github.com/neusbox/neu_box/releases) 下载与目标机器
架构匹配的 `neuboxd` RPM 包含 Worker、client 和 runtime：

```bash
sudo dnf install ./neuboxd-<version>-<release>.<arch>.rpm
sudoedit /etc/neu-box/worker.env  # RPM 已提供默认配置；按节点需要修改
sudo neubox node setup
curl -fsS http://127.0.0.1:59075/healthz
# 维护窗口内运行验收
sudo neubox node test
```

安装后只有两个主要程序：`neuboxd`（Worker/守护进程）和 `neubox`（客户端，
`/usr/local/bin/neubox`）。`neubox node ...` 是本机维护入口，只作用于运行命令的
这台机器，不会根据 `NEU_BOX_URL` 去远程执行管理员操作。

`neubox node setup` 自动查找本机 runc，生成或迁移 runtime 配置，迁移并检查数据库，以暂停状态启动
Worker；同时合并并校验 Docker 配置。需要重启 Docker 时会询问 `y/N`，选 Y 则等待 Docker
启动并恢复调度；选 N 则让 Worker 保持暂停，按提示手动重启 Docker 后运行
`sudo neubox node resume`。默认等待 Worker 启动 60 秒，可用
`--timeout` 调整。仅当自动查找不到 runc，或需要指定另一实现时，
才使用 `sudo neubox node setup --real-runc /实际路径`；生成的配置可查看
`/etc/neu-box/runtime.env`。
Worker 默认监听 `0.0.0.0:59075`，运维入口是 `neubox node`；
客户端是 `/usr/local/bin/neubox`。RPM 安装脚本不改 `daemon.json`；`setup` 在安装后
设置 `default-runtime` 和 `runtimes.neu-box-runtime.path`。非交互环境默认暂缓重启，
可用 `sudo neubox node setup --restart-docker` 自动完成。详见 [部署手册](docs/deployment.md)。

`setup` 通过后跑 `neubox node test` 做验收：套件随 RPM 安装在
`/usr/libexec/neu-box/tests/`，是一个自带 pytest 的 PyInstaller 产物（部署机不需要
Python），打真实 HTTP API、真实任务、真实设备、真实容器，最后几条用例还会按维护
流程停/起 Worker（给 MainPID 发 SIGTERM、再用 `setup` 拉起）。
它包含 CLI `submit --script` 工作流。普通容器用例使用本机已有镜像；没有 Docker
或本机没有镜像时跳过容器用例。Worker 不通、没有空闲卡、卡数不够或已安装
Docker 的 `default-runtime` 配置错误时会失败并说明原因。要在维护窗口、以 root 运行，参数见
`neubox node test --help`。详见
[部署与升级手册](docs/deployment.md#api-与实机验收)。

### 日常管理

服务与日志用 systemd 工具做**只读观察**（`status` / `is-active` / `journalctl`）；
服务的停/起属于维护动作，由运维入口负责：

```bash
/usr/libexec/neu-box/neuboxd/neuboxd --version  # 查看 Worker 版本
sudo systemctl status neuboxd.service          # 查看服务状态
sudo journalctl -u neuboxd.service -n 100 -f   # 跟踪 Worker 日志
sudo neubox node pause           # 唯一的停服路径：排空 → 备份 → cleanup → 停服
sudo neubox node setup           # 唯一的启动路径：迁移 → 拉起 → 健康检查 → 恢复调度
sudo neubox node db status       # 查看数据库 schema 状态
sudo neubox node db backup       # 创建一致的 SQLite 备份
```

`RefuseManualStop=yes` 是刻意的：`systemctl stop` 和 `systemctl restart` 会被
systemd 拒绝，因为直接停服务会跳过排空、备份和旧 BPF 清理。

日常升级用一条固定命令，它按顺序完成暂停、安装或重装、setup 和健康检查：

```bash
sudo neubox node update ./neuboxd-latest.<arch>.rpm
```

发版产物同时包含带构建号的 `neuboxd-<version>-<release>.<arch>.rpm` 与稳定别名
`neuboxd-latest.<arch>.rpm`，用别名就不必手抄构建号。也可以显式给出任意包的
路径；不要用 `*.rpm` 通配符，它会一次展开成多个参数。

从带独立 `neuboxctl` 的旧包升级时，`node update` 会自动识别旧 daemon 并用旧
私有入口完成暂停这一步（旧入口可能是 `/usr/libexec/neu-box/bin/neuboxctl` 或
`/usr/libexec/neu-box/neuboxctl/neuboxctl`，按实际存在的那一个，不要假设版本
与路径的对应关系），装完新包后一律调用新程序的维护模式。新包不再包含
`neuboxctl`，也不提供它作为公开命令。

旧版 `pause` 暂停接收新任务及分配沙盒，等待运行任务和沙盒结束，再备份数据库与配置、
清理旧 BPF，全部成功后才停服；pending 任务保留，等待新版 `setup` 完成后继续执行。
`pause` 默认一直等待，`--timeout <秒>` 可限制等待时间；等待超时、备份或清理失败会报错，
Worker 保持在线且暂停，不会自动杀任务或继续升级。

完整的安装、升级、目录权限和 Release 资产规范见
[部署与升级手册](docs/deployment.md)；native helper、BPF maps 和设备预留语义见
[沙盒说明](docs/sandbox.md)。

## 使用 `neubox`

`neubox` 直连 Worker，不经过 WebUI：

```bash
# 检查 Worker 和 API 兼容性
neubox check

# 本机节点维护（只管理运行命令的这台机器）
sudo neubox node status
sudo neubox node update ./neuboxd-latest.<arch>.rpm

# 当前终端独占两张设备卡
neubox acquire --device-num 2
neubox release

# 新开临时宿主机 shell；退出后自动释放
neubox shell --device-num 2

# 提交四卡任务并增量跟踪日志
neubox submit --device-num 4 --priority 1 --wait -- python train.py

# 提交多步脚本；按原文保存，任务在脚本退出后清理沙盒
neubox submit --device-num 2 --script - <<'SH'
set -e
cd /data/project
neubox docker run --rm -v /data:/data training:latest python /data/train.py
SH

# 项目和输出保留在宿主机
neubox submit --image training:v1 --project --output ./runs/exp1 \
  --wait -- python train.py

# 已有容器的授权状态；换卡需在目标沙盒里重启容器
neubox docker status my-container
neubox docker restart my-container
```

完整参数见 [客户端说明](native/client/README.md)。

## HTTP API

Worker API v2 的基础地址默认为 `http://<worker-host>:59075`：

```bash
curl http://127.0.0.1:59075/healthz
curl http://127.0.0.1:59075/status
```

主要资源：

| 接口 | 用途 |
|---|---|
| `POST /tasks` | 提交异步任务 |
| `GET /tasks/<task_id>` | 查询任务状态与结果 |
| `GET /tasks/<task_id>/log` | 分段或完整读取任务日志 |
| `DELETE /tasks` | 删除或取消任务 |
| `GET /maintenance` | 查询暂停状态以及是否已可维护 |
| `POST /sandbox/acquire` | 为 Worker 宿主机 PID 分配终端沙盒 |
| `POST /sandbox/release` | 释放终端沙盒与设备 |
| `GET /sandbox/list` | 查询沙盒、设备与 PID 快照 |

请求格式、状态码、日志轮询方式和容器身份模型见
[Worker HTTP API](docs/worker-api.md)。

## 兼容性

兼容性由**协议与能力**决定，不比对业务版本字符串：

| 依据 | 说明 |
|---|---|
| `API_VERSION = 2` | Worker HTTP 契约；破坏性变更时才递增 |
| schema version | SQLite 迁移的最大编号 |
| 架构与原生 ABI | ELF 架构、OCI runtime spec、hook phase |
| 客户端能力 | `neubox --json version` 列出 `capabilities` |

Worker、客户端与 RPM 的展示版本可以不同。部署前用 `neubox check` 或 `/healthz`
核对真实的 API 版本与 schema；`neubox node status` 会同时给出本机安装的包、
服务状态、维护模式与健康摘要。

## 隔离边界

- eBPF 策略限制的是设备文件的后续打开，不会主动终止在设备预留前已经持有访问的进程。
- Worker 在每次分配前检测沙盒外设备占用；共享节点仍建议所有使用方统一通过 Neu Box 申请设备。
- Reaper 以内核 cgroup 的递归进程状态为准；只有沙盒内最后一个进程退出后才释放设备。
- Neu Box 提供节点内资源仲裁与隔离，不替代集群级身份认证、网络边界或厂商驱动安全机制。

## 开发与测试

```bash
git clone --recurse-submodules https://github.com/neusbox/neu_box.git
cd neu_box

uv sync --frozen --all-groups

# 构建当前架构 RPM（输出到 dist/rpm）
uv run --frozen --group build deploy/build_release.py
```

构建原生沙盒还需要 GNU Make、C++17 编译器、支持 BPF target 的
Clang、`pkg-config`、libbpf 1.0+ 开发包，以及提供 `readelf` 的
binutils，详见
[部署与升级手册](docs/deployment.md#构建-rpm)。

实机验收套件在 `tests/deployment/`：pytest 写的，覆盖
基本盘、单卡、多卡、调度、容器、client、脚本提交、收尸和停机
维护。执行顺序是不碰卡的在前，会停/起 Worker 的维护组独占最后。各组使用 fixture
检查前置条件；缺少可选 Docker 时跳过容器用例，核心前置缺失时报错。它被打成 PyInstaller onedir 产物随 RPM
安装到 `/usr/libexec/neu-box/tests/`，对已部署的 Worker 用
`neubox node test` 运行。它会创建真实任务、占用设备、起真实容器，还会重启
Worker，应在维护窗口以 root 执行。

开发机上这套用例默认**不参与** `pytest tests/`（它需要一台部署好的机器）；要跑
就显式走入口：

```bash
uv run --frozen python tests/deployment/run.py --url http://127.0.0.1:59075
```

## 仓库结构

```text
src/neu_box/          Worker 应用、任务执行、沙盒与设备管理
native/client/        Go 命令行客户端
native/runtime/       Go OCI runtime 与 hook
native/sandbox/       C++17 沙盒 CLI、libbpf 用户态实现与 BPF 源码
deploy/               RPM 构建、配置和 systemd unit
docs/                 API、部署、配置、测试与数据库迁移文档
thirds/webui/         WebUI submodule
```

## 文档

| 文档 | 内容 |
|---|---|
| [部署与升级手册](docs/deployment.md) | RPM 安装、升级、权限与日志 |
| [提交接口设计](docs/submit-interface-design.md) | 终端、容器与 submit 的交互约定 |
| [Worker 配置](docs/configuration.md) | `worker.env` 变量、旧键迁移与生效方式 |
| [Worker 测试](docs/testing.md) | 单元、集成、native 与发布前测试 |
| [Worker HTTP API](docs/worker-api.md) | API v2 契约、任务、日志和终端沙盒 |
| [容器归属登记](docs/container-registration.md) | `/container/register` 的 Worker 侧流程、锁序与失败语义；runtime 侧见 [runtime hook](native/runtime/docs/runtime-hook.md) |
| [设备隔离原理](docs/isolation.md) | 预留表 / mnt ns 委托 / 驱动 UDA 表三层怎么合起来保证隔离，以及 release、exec、stop→start 各条路径的结论 |
| [数据库迁移手册](docs/database-migrations.md) | Schema 版本、迁移开发与部署检查 |

## 版本与发布

- `__version__`（`src/neu_box/__init__.py`）是低频展示信息，构建时注入客户端
- `API_VERSION` 与数据库 schema 版本是真正的兼容性依据
- 构建入口为 `deploy/build_release.py`，产物写入 `dist/rpm/`
- RPM Release 默认自动生成 UTC 构建标识，无需手工改号；`--release` 用于复现
- 产物包含带构建号的包和一份 `neuboxd-latest.<arch>.rpm` 稳定别名
- 构建不会因为 Worker、客户端与 RPM 展示版本不同而拒绝工作；`manifest.json`
  记录实际值用于排错
- GitHub Release 使用 `v<version>` tag，并为 x86_64、aarch64 分别发布一个 RPM

## 参与项目

问题与功能建议请提交到 [GitHub Issues](https://github.com/neusbox/neu_box/issues)。
提交代码前请同步更新相关 API 或部署文档。

## License

许可条款见 [LICENSE](LICENSE)。
