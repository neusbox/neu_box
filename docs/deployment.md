# Neu Box 节点组件部署与升级手册

## 部署

```bash
# 首次安装：一个 RPM 安装两个主要程序 neuboxd（Worker/daemon）与 neubox（客户端）
# 这时 neubox 还不存在，所以用 dnf 直接装包。
sudo dnf install ./neuboxd-<version>-<release>.<arch>.rpm
sudoedit /etc/neu-box/worker.env          # RPM 已装默认配置，按节点需要修改
sudo neubox node setup                    # 配置 runtime 与 Docker、迁移数据库、启动 Worker
docker info --format '{{.DefaultRuntime}}'  # 应为 neu-box-runtime
curl -fsS http://127.0.0.1:59075/healthz
sudo neubox node test

# 日常升级：一条固定命令，不需要手改版本号
sudo neubox node update ./neuboxd-latest.<arch>.rpm
```

`neubox node update` 先做不改状态的预检（包、架构、`dnf`/`rpm`、节点组件），
任何一项缺失都在停服前失败。通过后是有序编排：暂停旧 Worker（排空、备份、清理
设备、停服）→
用 `dnf reinstall` 或本地 RPM `install` 换上用户指定的包 → 用**新程序**的维护
模式 `setup` 并做健康检查。安装后会用 `rpm -q` 确认装上的正是用户给的那个包，
所以"包管理器返回成功但什么都没换"不会被当成升级成功。若 `setup` 因为 Docker
配置需要重启而保持暂停，命令以非 0 退出并提示重启 Docker 后执行
`neubox node resume`，不会假报已就绪。

发版时构建会同时输出带构建号的 `neuboxd-<version>-<release>.<arch>.rpm` 和一份
稳定别名的 `neuboxd-latest.<arch>.rpm`（内容相同）。日常升级用别名就有一条固定
命令；带构建号的产物保留用于排错与复现。显式指定包路径同样可用，不会用通配符
一次传入多个包。

`pause` 是升级前必须执行的停服路径：排空任务和沙盒、备份数据库和配置、清理旧 BPF pins 后停止 Worker；`setup` 是唯一启动路径：迁移旧配置和 SQLite schema，加载新版 BPF，`/healthz` 通过后恢复调度。启动和停止统一走 `neubox node setup` / `pause`，只读观察使用 `systemctl status`、`journalctl`；等待超时可用 `--timeout <秒>` 调整。

### 从带 `neuboxctl` 的旧版本迁移

旧版本把管理命令装成独立的 `neuboxctl` 程序。新包不再包含它，
但升级路径仍然可用：

```bash
# 旧 Worker 正在运行时，新客户端的 node update 会自动回退到旧私有入口暂停。
sudo neubox node update ./neuboxd-latest.<arch>.rpm
```

如果新客户端还没安装，也可以先手工停服再装包。旧包可能把管理命令装在下列
两条私有路径之一（同一个安装不会两者都有），按**实际存在**的那一个执行，不要
假设某个版本号对应某一条路径：

```bash
sudo /usr/libexec/neu-box/bin/neuboxctl pause
# 上面不存在时改用 bundle 内的入口：
sudo /usr/libexec/neu-box/neuboxctl/neuboxctl pause

sudo dnf install ./neuboxd-latest.<arch>.rpm
sudo neubox node setup
```

装完新包后这些旧路径都不再存在，所有维护动作统一写 `neubox node ...`。

兼容检测只保留在升级窗口里：`neubox node` 会用真实的维护模式探测判断本机
daemon 是否支持内嵌维护；只有旧 daemon 不认识它时，才回退到旧私有
`neuboxctl` 完成**暂停**这一步。装完新包后一律调用新程序的维护模式，且新包
的安装清单里绝不包含 `neuboxctl`。

`pause` 备份数据库时，也会把现有的 `worker.env` 和 `runtime.env` 复制到同一备份目录；
runtime 配置备份以 `.runtime.env` 结尾。

`setup` 从 `worker.env` 的 `NEU_BOX_PORT` 配置 runtime 的 Worker 地址，并生成或迁移
`/etc/neu-box/runtime.env`。它默认自动查找本机 runc；若找不到，
或需要显式选择另一个 runtime，使用
`sudo neubox node setup --real-runc /实际路径`。没有 Docker 的宿主机任务节点可以直接
运行 `setup`。`setup` 每次都会同步 Worker 地址；runtime 的其他手工配置保持不变。
`setup` 会打印实际使用的 Worker URL、hook 和 runc 路径；需要检查文件内容时，
查看 `/etc/neu-box/runtime.env`。RPM 安装脚本不编辑 Docker 配置、不启动 Worker、
不重启 dockerd；这些动作由显式的 `neubox node setup` 完成。

`setup` 自动将下面两个键合并进 `/etc/docker/daemon.json`，保留其他键和值。
写入前调用 `dockerd --validate`，并备份旧文件。没有 Docker 的节点跳过这一步。
如果原本配置了其他默认运行时，`setup` 会停止并提示人工核对调用链：

```json
{
  "default-runtime": "neu-box-runtime",
  "runtimes": {
    "neu-box-runtime": {"path": "/usr/libexec/neu-box/neu-box-runtime"}
  }
}
```

若 Docker 已加载该配置，`setup` 不重启。否则交互终端会询问是否重启 Docker：选 Y
则等待 Docker 启动、验证默认运行时，再恢复 Worker 调度；选 N 则退出并保持 Worker
暂停。此时在维护窗口手动运行 `sudo systemctl restart docker`，确认
`docker info --format '{{.DefaultRuntime}}'` 输出 `neu-box-runtime`，最后运行
`sudo neubox node resume`。非交互环境默认选择 N；可用 `neubox node setup --restart-docker` 自动重启。
Docker 重启可能停止当前运行的容器，请先检查 `docker ps`。

## API 与实机验收

`neubox node test` 会访问真实 API、运行任务、占用设备、
启动容器，最后的维护用例还会停/起 Worker。必须在维护窗口以 root 执行。
套件不自动拉取镜像。没有 Docker 或本机没有镜像时跳过容器用例；
Worker、设备等核心前置条件缺失时仍报告失败。

普通容器用例默认使用本机已有镜像；需要指定时，用 `NEU_BOX_CONTAINER_IMAGE`
选择带 `/bin/sh` 的镜像。

```bash
sudo neubox node test
```

如需指定普通容器镜像，可在命令前设置 `NEU_BOX_CONTAINER_IMAGE`。套件还覆盖 CLI 的
`neubox submit --script` 文件快照、stdin 脚本退出码，以及脚本中执行
`neubox docker run --rm` 后的容器和设备清理。

## 部署依赖

目标节点机器要求：

| 项目 | 要求 | 必选/可选 |
|---|---|---|
| 操作系统 | Linux | 必选 |
| 架构 | `x86_64` / `aarch64` | 必选 |
| init | systemd | 必选 |
| cgroup | cgroup v2 | 必选 |
| 内核 | 5.11+，启用 cgroup device BPF | 必选 |
| BTF | `/sys/kernel/btf/vmlinux` 存在（`CONFIG_DEBUG_INFO_BTF=y`） | 必选 |
| 权限 | root 或可用的 sudo | 必选 |
| 必需工具 | `/bin/bash` | 必选 |
| 设备工具 | 对应厂商的驱动和状态工具，例如 `npu-smi` 或 `nvidia-smi` | 必选 |
| 容器场景 | Docker、`neu-box-runtime` 与 `neu-box-hook` | 可选 |

检查系统依赖：

```bash
uname -m
systemctl --version
test -f /sys/fs/cgroup/cgroup.controllers   # cgroup v2
test -f /sys/kernel/btf/vmlinux             # BPF CO-RE 必需
ldconfig -p | grep libbpf                   # native sandbox 动态链接依赖，由 dnf 安装

# 容器场景（可选）
command -v docker
test -x /usr/libexec/neu-box/neu-box-hook
docker info --format '{{.DefaultRuntime}}'   # 期望 neu-box-runtime
```

`/sys/kernel/btf/vmlinux` 缺失时 BPF CO-RE 无法加载，Worker `setup` 健康检查会失败。

## 构建打包

构建机需要 Linux，架构通常与目标机一致。依赖如下：

| 依赖 | 要求 | 用途 |
|---|---|---|
| `uv` | - | 管理 Python 依赖和构建环境 |
| Go | 1.21.4+ | 构建 client 与 OCI runtime/hook |
| PyInstaller | - | 打包 Worker 与验收套件 |
| GNU Make | - | 构建 native sandbox |
| C++17 编译器 | - | 编译 native sandbox |
| Clang | 支持 BPF target | 编译 `device_block.o` |
| `pkg-config` | - | 发现并链接 libbpf |
| libbpf | 1.0+ 开发包 | native sandbox 链接 |
| `rpmbuild` | - | 生成 RPM |
| binutils | 提供 `readelf` | 解析 ELF 依赖 |

检查构建依赖：

```bash
uname -m
uv --version
uv run --frozen --group build pyinstaller --version
command -v make
command -v c++
command -v clang
command -v pkg-config
pkg-config --modversion libbpf
command -v rpmbuild
command -v readelf
go version
```

构建前如果 shell 里已经激活了别的虚拟环境，先清掉：

```bash
unset VIRTUAL_ENV
uv sync --frozen --all-groups
```

构建命令：

```bash
uv run --frozen --group build deploy/build_release.py
```

开发后、构建发布前需确保测试通过，详见[测试文档](testing.md)。

### 版本与构建标识

| 字段 | 来源 | 作用 |
|---|---|---|
| RPM `Version` | `src/neu_box/__init__.py` 的 `__version__` | 低频信息，包格式要求 |
| RPM `Release` | 默认自动生成的 UTC 构建标识 | 区分同版本的多次构建 |
| `API_VERSION` | `src/neu_box/__init__.py` | **真实兼容性依据**：HTTP 协议版本 |
| schema version | `src/neu_box/migrations/` 的最大编号 | **真实兼容性依据**：数据库结构 |

`Release` 默认形如 `20250304T050607Z.1a2b3c4d`：精确到秒再加 8 位十六进制随机后缀，同一构建链只
生成一次并透传给 RPM 打包。两个构建入口（`deploy/build_release.py` 与
`deploy/rpm/build_rpm.py`）行为一致，都不需要人工改号；需要复现某次构建时用
`--release <值>` 显式指定。

Worker、客户端与 RPM 的业务版本字符串**可以不同**，构建、启动和验收都不会因此
拒绝工作：打包时会把三者实际值写进 `/usr/share/neu-box/manifest.json` 供排错，
真正的检查只有角色、API 版本、schema、架构、原生 ABI、所需能力与二进制来源。
`build_rpm.py` 会用只读自检探测**实际待打包的 Worker**（`__node_maintenance__
self-check --json`）来确认角色、API、schema 与维护模式，而不是只看退出码。

构建完成后检查产物：

```bash
ls -l dist/rpm/neuboxd-*.rpm          # 带构建号的产物
ls -l dist/rpm/neuboxd-latest.*.rpm   # 稳定别名副本（内容相同）

rpm -qpi dist/rpm/neuboxd-latest.*.rpm
rpm -qpl dist/rpm/neuboxd-latest.*.rpm | grep -E 'neubox|neu-box-(runtime|hook|deployment-tests)'
# 新包不应再包含任何独立的管理 CLI 程序
rpm -qpl dist/rpm/neuboxd-latest.*.rpm | grep -c neuboxctl   # 期望 0
rpm -qpR dist/rpm/neuboxd-latest.*.rpm
```

构建产物本地自检：

```bash
build/release/pyinstaller-dist/neu-box-deployment-tests/neu-box-deployment-tests --self-check
```

## 程序的运行时组织

升级时按类别处理：程序文件由 RPM 管理，配置和数据库由 `setup` 迁移，BPF 和运行时状态由 `pause` 清理、`setup` 重建。路径如下：

```shell
# 程序文件：RPM 安装和管理，不迁移
/usr/libexec/neu-box/neuboxd/                   neuboxd bundle（Worker + 本机维护模式）
/usr/libexec/neu-box/device_block.o             预编译 BPF object
/usr/libexec/neu-box/neu-box-sandbox            native sandbox
/usr/local/bin/neubox                            Go client，唯一公开命令
/usr/libexec/neu-box/neu-box-runtime             OCI runtime wrapper
/usr/libexec/neu-box/neu-box-hook                OCI hook
/usr/lib/systemd/system/neuboxd.service         systemd unit

# 配置：setup 迁移旧键；runtime 的 Worker URL 跟随 NEU_BOX_PORT
/etc/neu-box/worker.env                         Worker 配置
/etc/neu-box/runtime.env                        OCI runtime 配置，由 setup 生成或迁移

# 数据库：setup 迁移 schema，pause 备份，pending 任务保留
/var/lib/neu-box/worker/neu_box.db              SQLite 数据库
/var/lib/neu-box/worker/neu_box.db.paused       暂停标记

# 数据与日志：不迁移、不删除；pause 备份数据库和配置
/var/lib/neu-box/worker/task-logs/              任务日志
/var/log/neu-box/                               Worker 日志
/var/backups/neu-box/                           数据库和配置备份

# 运行时状态：pause 清理，setup 重建
/run/neu-box/sandbox-state/                     沙盒运行时状态
```

安装后只有两个主要程序：`neuboxd`（Worker/守护进程）和 `neubox`（客户端，
`/usr/local/bin/neubox`，唯一的公开命令）。

`neuboxd` 作为 systemd 服务时只跑 `serve`，不暴露 `setup`/`pause`/`resume`/
`db`/`sandbox`/`test` 这些公开子命令。同一份程序另有一个隐藏的、一次性的维护
模式（`__node_maintenance__`），只由本机 `neubox node ...` 调用：它是独立短进程，
不启动后台服务，也不产生任何远程管理员 API。维护实现随 `neuboxd` 一起打包
（`src/neu_box/node_maintenance.py`），所以**服务与维护共用同一份 Python 运行时**
（取消了原来独立的 ctl 运行时）。验收套件仍是单独的 PyInstaller 产物，自带一份
运行时，不算在这一次合并里。

所有 `neubox node ...` 动作只管理**运行命令的这台机器**：它们不读 `NEU_BOX_URL`，
`node status` 的健康检查只连本机 `worker.env` 里的端口。需要 root 的动作请按命令
自己使用 `sudo`，客户端不会自动提权。`--config` 可写在动作前或后，缺值会报用法
错误且不执行动作。目前只有 `node status` 支持 `--json`，其他 node 动作会明确拒绝
而不是输出伪 JSON。客户端仍可独立安装，用于远程 `submit`/`list`/`wait` 等日常操作。
配置变量见 [配置文档](configuration.md)。
