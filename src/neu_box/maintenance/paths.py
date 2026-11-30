"""Installed private executable paths shared by setup and its diagnostics."""

from pathlib import Path


# 面向用户的维护入口是公开的 ``neubox node ...``；下面的私有 daemon 路径只是
# 安装布局的一部分，提示信息一律指向 neubox，不暴露内部长路径。
NEUBOX_BIN = Path("/usr/local/bin/neubox")
NODE_DAEMON = Path("/usr/libexec/neu-box/neuboxd/neuboxd")
RUNTIME_BIN = Path("/usr/libexec/neu-box/neu-box-runtime")
HOOK_BIN = Path("/usr/libexec/neu-box/neu-box-hook")
