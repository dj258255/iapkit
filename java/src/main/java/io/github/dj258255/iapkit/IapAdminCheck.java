package io.github.dj258255.iapkit;

import jakarta.servlet.http.HttpServletRequest;

/** 운영자 요청인지 본다. 빈이 없거나 false면 운영자 경로는 없는 경로처럼 404다. */
@FunctionalInterface
public interface IapAdminCheck {
    boolean isAdmin(HttpServletRequest request);
}
