"""Shared build metadata for the two RPM build entry points.

两个入口（``deploy/build_release.py`` 和 ``deploy/rpm/build_rpm.py``）必须对默认
Release 表现一致：都不需要人工改号，都由同一个生成器给出一个 UTC 构建标识，
并且同一次构建链只生成一次后透传。业务版本字符串（``__version__``）只是低频
信息，构建和运行都不因为它不同而拒绝工作。

RPM 的 Version/Release 字段本身是包格式要求的，必须保留；这里生成的是 Release。
"""

from __future__ import annotations

import secrets
from datetime import datetime, timezone


def generate_build_id(now: datetime | None = None) -> str:
    """生成一个 UTC 构建标识。

    精确到秒足以区分正常构建，再补 8 位十六进制（32 bit）随机后缀，避免并行
    构建或同一秒内的重复构建撞在同一个 Release 上。32 bit 的空间让"同秒生成
    几十次"这种正常场景的碰撞概率低到可以忽略。字符集满足 RPM Release 的路径
    安全要求（不含 '-'）。
    """
    moment = (now or datetime.now(timezone.utc)).astimezone(timezone.utc)
    stamp = moment.strftime("%Y%m%dT%H%M%SZ")
    return f"{stamp}.{secrets.token_hex(4)}"


def resolve_release(explicit: str | None) -> str:
    """显式 ``--release`` 供复现；否则自动生成。"""
    if explicit:
        return explicit
    return generate_build_id()
