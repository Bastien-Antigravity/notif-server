#!/usr/bin/env python
# coding:utf-8
# =============================================================================================
# ESSENTIAL PROCESS:
# Defines the typed exception raised when notification dispatch over libnotif fails.
#
# DATA FLOW:
# libnotif non-zero return code + Notif_GetLastError -> NotifError(message, code)
#
# KEY PARAMETERS:
# - message: Detailed RPC or FFI error message.
# - code: Numeric status code returned by libnotif.
# =============================================================================================


# ---------------------------------------------------------------------------------------------
class NotifError(Exception):
    """Exception raised when notification dispatch fails."""

    Name = "NotifError"

    # -----------------------------------------------------------------------------------------
    def __init__(self, message: str, code: int = 0) -> None:
        super().__init__(message)
        self.code = code
