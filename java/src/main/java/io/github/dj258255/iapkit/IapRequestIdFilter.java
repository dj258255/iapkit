package io.github.dj258255.iapkit;

import jakarta.servlet.FilterChain;
import jakarta.servlet.ServletException;
import jakarta.servlet.http.HttpServletRequest;
import jakarta.servlet.http.HttpServletResponse;
import java.io.IOException;
import org.springframework.web.filter.OncePerRequestFilter;

/**
 * 키트 경로(/iap/**, /admin/iap/**)마다 요청 ID를 정해 이 스레드에 싣고 응답 헤더로 돌려준다(Go판 wrap).
 * 오류 응답에도 헤더가 있다. 키트 밖의 경로는 건드리지 않는다.
 */
public class IapRequestIdFilter extends OncePerRequestFilter {
    @Override
    protected boolean shouldNotFilter(HttpServletRequest req) {
        String ctx = req.getContextPath();
        String path = req.getRequestURI();
        if (ctx != null && !ctx.isEmpty() && path.startsWith(ctx)) path = path.substring(ctx.length());
        return !(path.equals("/iap") || path.startsWith("/iap/") || path.startsWith("/admin/iap/"));
    }

    @Override
    protected void doFilterInternal(HttpServletRequest req, HttpServletResponse res, FilterChain chain) throws ServletException, IOException {
        String prev = IapRequestId.current();
        String id = IapRequestId.of(req);
        res.setHeader(IapRequestId.HEADER, id);
        IapRequestId.set(id);
        try {
            chain.doFilter(req, res);
        } finally {
            if (prev == null) IapRequestId.clear(); else IapRequestId.set(prev);
        }
    }
}
