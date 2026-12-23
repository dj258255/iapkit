package io.github.dj258255.iapkit.pay;

import com.sun.net.httpserver.Headers;
import com.sun.net.httpserver.HttpServer;
import java.io.IOException;
import java.io.UncheckedIOException;
import java.net.InetSocketAddress;
import java.net.URLDecoder;
import java.nio.charset.StandardCharsets;
import java.util.ArrayList;
import java.util.HashMap;
import java.util.List;
import java.util.Map;
import java.util.concurrent.CopyOnWriteArrayList;
import java.util.function.Function;

/** 어댑터 시험이 쓰는 로컬 가짜 PG. 받은 요청을 적어 둔다 */
final class PgFakeServer implements AutoCloseable {
    record Req(String method, String path, String rawQuery, Headers headers, String body) {
        String header(String name) { return headers.getFirst(name); }

        Map<String, String> query() { return pairs(rawQuery); }

        Map<String, String> form() { return pairs(body); }

        private static Map<String, String> pairs(String s) {
            Map<String, String> m = new HashMap<>();
            if (s == null || s.isEmpty()) return m;
            for (String p : s.split("&")) {
                String[] kv = p.split("=", 2);
                m.putIfAbsent(URLDecoder.decode(kv[0], StandardCharsets.UTF_8), kv.length < 2 ? "" : URLDecoder.decode(kv[1], StandardCharsets.UTF_8));
            }
            return m;
        }
    }

    record Res(int status, String body, Map<String, String> headers) {
        Res(int status, String body) { this(status, body, Map.of()); }
    }

    final List<Req> seen = new CopyOnWriteArrayList<>();
    private final HttpServer server;

    PgFakeServer(Function<Req, Res> reply) {
        try {
            server = HttpServer.create(new InetSocketAddress("127.0.0.1", 0), 0);
        } catch (IOException e) {
            throw new UncheckedIOException(e);
        }
        server.createContext("/", x -> {
            Req r = new Req(x.getRequestMethod(), x.getRequestURI().getRawPath(), x.getRequestURI().getRawQuery(), x.getRequestHeaders(),
                    new String(x.getRequestBody().readAllBytes(), StandardCharsets.UTF_8));
            seen.add(r);
            Res res = reply.apply(r);
            byte[] out = res.body().getBytes(StandardCharsets.UTF_8);
            res.headers().forEach((k, v) -> x.getResponseHeaders().set(k, v));
            x.sendResponseHeaders(res.status(), out.length == 0 ? -1 : out.length);
            if (out.length > 0) x.getResponseBody().write(out);
            x.close();
        });
        server.start();
    }

    String url() { return "http://127.0.0.1:" + server.getAddress().getPort(); }

    Req last() { return seen.get(seen.size() - 1); }

    /** 만든 서버를 모아 두었다가 시험이 끝나면 닫는다 */
    static final class Servers {
        private final List<PgFakeServer> open = new ArrayList<>();

        PgFakeServer serve(Function<Req, Res> reply) {
            PgFakeServer s = new PgFakeServer(reply);
            open.add(s);
            return s;
        }

        void close() {
            open.forEach(PgFakeServer::close);
            open.clear();
        }
    }

    @Override public void close() { server.stop(0); }
}
