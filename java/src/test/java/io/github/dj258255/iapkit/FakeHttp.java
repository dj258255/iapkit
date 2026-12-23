package io.github.dj258255.iapkit;

import com.sun.net.httpserver.HttpServer;
import java.io.IOException;
import java.net.InetSocketAddress;
import java.nio.charset.StandardCharsets;

/** 시험용 로컬 HTTP 서버. 실제 애플 · 구글을 부르지 않는다 */
public final class FakeHttp implements AutoCloseable {
    public record Req(String method, String path, String query, String auth, String body) {}

    public record Res(int status, String body) {}

    public interface Handler {
        Res handle(Req req) throws Exception;
    }

    private final HttpServer server;

    public FakeHttp(Handler handler) {
        try {
            server = HttpServer.create(new InetSocketAddress("127.0.0.1", 0), 0);
        } catch (IOException e) {
            throw new java.io.UncheckedIOException(e);
        }
        server.createContext("/", x -> {
            Res res;
            try {
                res = handler.handle(new Req(x.getRequestMethod(), x.getRequestURI().getPath(), x.getRequestURI().getRawQuery(),
                        x.getRequestHeaders().getFirst("Authorization"), new String(x.getRequestBody().readAllBytes(), StandardCharsets.UTF_8)));
            } catch (Exception e) {
                res = new Res(599, "");
            }
            byte[] out = res.body().getBytes(StandardCharsets.UTF_8);
            x.getResponseHeaders().set("Content-Type", "application/json");
            x.sendResponseHeaders(res.status(), out.length == 0 ? -1 : out.length);
            if (out.length > 0) x.getResponseBody().write(out);
            x.close();
        });
        server.start();
    }

    public String url() { return "http://127.0.0.1:" + server.getAddress().getPort(); }

    @Override public void close() { server.stop(0); }
}
