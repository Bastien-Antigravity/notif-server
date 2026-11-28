#!/usr/bin/env python
# coding:utf-8
# =============================================================================================
# ESSENTIAL PROCESS:
# Standalone Python client wrapper for notif-server via the libnotif CGO shared library bridge.
# Failure Policy: Fail-Fast on missing target_addr or unresolvable libnotif binary; raise
# NotifError with FFI diagnostic string on non-zero C ABI return codes.
#
# DATA FLOW:
# Python Application -> NotifClient.send* -> libnotif (C ABI) -> gRPC Port 1027 -> notif-server
#
# KEY PARAMETERS:
# - target_addr: Target gRPC host:port of notif-server (e.g. "127.0.0.1:1027").
# - lib_path: Optional explicit filesystem path to libnotif shared library.
# =============================================================================================

from ctypes import (
    CDLL as ctypesCDLL,
    c_char_p as ctypesCharP,
    c_double as ctypesDouble,
    c_int as ctypesInt,
    c_void_p as ctypesVoidP,
    string_at as ctypesStringAt,
)
from os import getenv as osGetenv
from os.path import exists as osPathExists
from pathlib import Path as pathlibPath
from platform import system as platformSystem
from typing import Optional as typeOptional

from .exceptions import NotifError

__all__ = ["NotifClient", "NotifError"]


# ---------------------------------------------------------------------------------------------
class NotifClient:
    """
    Python wrapper for libnotif shared library.
    Dispatches direct, multi-channel notifications to notif-server.
    """

    Name = "NotifClient"

    # -----------------------------------------------------------------------------------------
    def __init__(self, target_addr: str = "", lib_path: typeOptional[str] = None) -> None:
        if not target_addr or not target_addr.strip():
            raise ValueError("target_addr cannot be empty")
        self.target_addr = target_addr.strip()
        self.timeout = 5.0
        self._lib = self._load_lib(lib_path)
        if not self._lib:
            raise RuntimeError("Could not load libnotif shared library")
        self._closed = False

    # -----------------------------------------------------------------------------------------
    def _load_lib(self, lib_path: typeOptional[str] = None) -> ctypesCDLL:
        resolved_path = lib_path or osGetenv("LIBNOTIF_PATH")

        if not resolved_path:
            sys_name = platformSystem()
            ext = ".dylib" if sys_name == "Darwin" else (".dll" if sys_name == "Windows" else ".so")
            pkg_dir = pathlibPath(__file__).resolve().parent
            candidates = [
                pkg_dir.parent.parent / "libnotif" / f"libnotif{ext}",
                pkg_dir.parent / "libnotif" / f"libnotif{ext}",
                pkg_dir / f"libnotif{ext}",
                pathlibPath(f"libnotif{ext}"),
                pathlibPath(f"/usr/local/lib/libnotif{ext}"),
            ]
            for candidate in candidates:
                if candidate.exists():
                    resolved_path = str(candidate.resolve())
                    break

        if not resolved_path or not osPathExists(resolved_path):
            raise RuntimeError(f"libnotif shared library not found (searched: {resolved_path})")

        handle = ctypesCDLL(resolved_path)
        handle.Notif_Send.argtypes = [ctypesCharP, ctypesCharP, ctypesCharP, ctypesCharP, ctypesCharP]
        handle.Notif_Send.restype = ctypesInt

        handle.Notif_SendWithTimeout.argtypes = [
            ctypesCharP,
            ctypesCharP,
            ctypesCharP,
            ctypesCharP,
            ctypesCharP,
            ctypesDouble,
        ]
        handle.Notif_SendWithTimeout.restype = ctypesInt

        handle.Notif_GetLastError.argtypes = []
        handle.Notif_GetLastError.restype = ctypesVoidP

        handle.Notif_FreeString.argtypes = [ctypesVoidP]
        handle.Notif_FreeString.restype = None

        handle.Notif_Close.argtypes = []
        handle.Notif_Close.restype = None

        return handle

    # -----------------------------------------------------------------------------------------
    def send(self, message: str, *tags: str) -> None:
        self.send_with_attachment("", message, "", *tags)

    # -----------------------------------------------------------------------------------------
    def send_alert(self, level: str, message: str, *tags: str) -> None:
        self.send_with_attachment(level, message, "", *tags)

    # -----------------------------------------------------------------------------------------
    def send_with_attachment(self, level: str, message: str, attachment: str = "", *tags: str) -> None:
        if self._closed:
            raise RuntimeError("client is closed")
        self._dispatch(level, message, attachment, *tags)

    # -----------------------------------------------------------------------------------------
    def _dispatch(self, level: str, message: str, attachment: str = "", *tags: str) -> None:
        tags_csv = ",".join(tags)
        target_b = self.target_addr.encode("utf-8")
        level_b = level.encode("utf-8")
        msg_b = message.encode("utf-8")
        att_b = attachment.encode("utf-8")
        tags_b = tags_csv.encode("utf-8")

        rc = self._lib.Notif_SendWithTimeout(
            target_b, level_b, msg_b, att_b, tags_b, ctypesDouble(self.timeout)
        )
        if rc != 0:
            err_ptr = self._lib.Notif_GetLastError()
            err_msg = ""
            if err_ptr:
                err_msg = ctypesStringAt(err_ptr).decode("utf-8", errors="replace")
                self._lib.Notif_FreeString(err_ptr)
            raise NotifError(f"SendNotification failed: {err_msg}", code=rc)

    # -----------------------------------------------------------------------------------------
    def close(self) -> None:
        self._closed = True
