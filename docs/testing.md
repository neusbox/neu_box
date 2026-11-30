# Neu Box Worker 测试

构建完成、发布前必须执行测试。以下命令假设已执行 `uv sync --frozen --all-groups`。

## 单元测试

```bash
uv run --frozen pytest -q tests/unit
```

## 集成测试

```bash
uv run --frozen pytest -q tests/integration
```

未提供 hook 二进制时，跨仓库用例会 skip；发布前建议显式指定：

```bash
NEU_BOX_HOOK_BIN=/path/to/neu-box-hook uv run --frozen pytest -q tests/integration
```

## 客户端与 runtime

```bash
(cd native/client && go vet ./... && go test ./...)
(cd native/runtime && go vet ./... && go test ./...)
```

客户端测试覆盖 `neubox node ...` 的帮助、参数转发（含 `--config` 位置）、退出码、
本机提权路径、缺失组件报错，以及 `node update` 的子进程序列与各条失败路径——
全部使用替身，不执行真实 `dnf`/`systemctl`/`docker`。

## 打包与部署契约

`tests/unit/test_build_contract.py` 校验版本解耦与打包契约：默认构建标识、Worker
探针（错误角色/API/缺维护模式仍失败）、包内不再有 `neuboxctl`、spec 的安装与提示。
`tests/unit/test_node_maintenance.py` 校验隐藏维护模式不会 serve、自检只读，以及
`setup` 健康校验只看 role/API/schema。

## native sandbox 单测

```bash
make -C native/sandbox BUILD_DIR="$PWD/build/native-sandbox" test
```

完整构建会执行 native `make all test`、PyInstaller 打包和验收套件 `--self-check`：

```bash
uv run --frozen --group build deploy/build_release.py
```

构建不需要手工改版本号：RPM Release 默认是自动生成的 UTC 构建标识，产物里还会
有一份 `neuboxd-latest.<arch>.rpm` 稳定别名。打包会用只读自检探测实际待打包的
Worker（角色、API、schema、维护模式），所以错误的 Worker bundle 或 `/bin/true`
这类同架构可执行文件都会被拒绝。

## 部署后验收

默认部署验收覆盖 Worker、设备调度、CLI 和容器路径。没有 Docker 或本机没有
镜像时，容器用例跳过；核心服务或设备前置缺失仍报告失败。套件不会拉取镜像。

在维护窗口以 root 执行：

```bash
sudo neubox node test
```

套件还验证真实 `neubox submit --script`：文件脚本在提交时保存快照、stdin 脚本
保留退出码、脚本中的 `neubox docker run --rm` 在任务结束后释放容器和设备。
完整前置条件和运行说明见[部署与升级手册](deployment.md#api-与实机验收)。
