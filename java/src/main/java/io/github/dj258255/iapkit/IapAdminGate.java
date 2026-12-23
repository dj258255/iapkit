package io.github.dj258255.iapkit;

import jakarta.servlet.http.HttpServletRequest;

/** 운영자 경로의 문. 모든 /admin/iap/* 컨트롤러가 이 판정을 쓰고, 거절하면 운영자가 아닐 때와 같은 응답을 낸다 */
final class IapAdminGate {
    private IapAdminGate() {}

    /**
     * {@link IapAdminCheck}가 참이고 다른 사이트에서 보낸 바꾸기 요청이 아니어야 한다. 브라우저는 Sec-Fetch-Site를 스스로 붙이므로
     * 쿠키로 운영자를 확인하는 앱에서 다른 사이트의 화면이 운영자 브라우저로 POST를 보내는 것을 막는다. 헤더가 없는 요청(서버, curl)은 지나간다.
     */
    static boolean allowed(IapAdminCheck admin, HttpServletRequest req) {
        String method = req.getMethod();
        if (!method.equals("GET") && !method.equals("HEAD") && "cross-site".equals(req.getHeader("Sec-Fetch-Site"))) return false;
        return admin != null && admin.isAdmin(req);
    }
}
