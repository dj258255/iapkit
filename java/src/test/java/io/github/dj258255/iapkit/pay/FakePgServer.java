package io.github.dj258255.iapkit.pay;

import com.fasterxml.jackson.databind.JsonNode;
import com.fasterxml.jackson.databind.ObjectMapper;
import com.sun.net.httpserver.HttpServer;
import java.io.IOException;
import java.io.UncheckedIOException;
import java.net.InetSocketAddress;
import java.net.URLDecoder;
import java.nio.charset.StandardCharsets;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.concurrent.CopyOnWriteArrayList;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;
import java.util.function.Function;

/** 국내 PG 어댑터 시험이 쓰는 로컬 가짜 서버. 실제 PG에는 보내지 않는다 */
final class FakePgServer implements AutoCloseable {
    record Req(String method, String path, String query, String authorization, String body) {
        JsonNode json() {
            try {
                return new ObjectMapper().readTree(body);
            } catch (IOException e) {
                throw new UncheckedIOException(e);
            }
        }

        Map<String, String> form() {
            Map<String, String> out = new LinkedHashMap<>();
            for (String p : body.split("&")) {
                String[] kv = p.split("=", 2);
                out.put(URLDecoder.decode(kv[0], StandardCharsets.UTF_8), URLDecoder.decode(kv[1], StandardCharsets.UTF_8));
            }
            return out;
        }
    }

    record Res(int status, String body) {}

    final List<Req> requests = new CopyOnWriteArrayList<>();
    volatile Function<Req, Res> reply;
    private final HttpServer server;
    private final ExecutorService pool = Executors.newCachedThreadPool();

    FakePgServer(Function<Req, Res> reply) {
        this.reply = reply;
        try {
            server = HttpServer.create(new InetSocketAddress("127.0.0.1", 0), 0);
        } catch (IOException e) {
            throw new UncheckedIOException(e);
        }
        server.setExecutor(pool);
        server.createContext("/", x -> {
            Req r = new Req(x.getRequestMethod(), x.getRequestURI().getRawPath(), x.getRequestURI().getRawQuery(),
                    x.getRequestHeaders().getFirst("Authorization"), new String(x.getRequestBody().readAllBytes(), StandardCharsets.UTF_8));
            requests.add(r);
            Res res = this.reply.apply(r);
            byte[] out = res.body().getBytes(StandardCharsets.UTF_8);
            if (res.status() / 100 == 3) x.getResponseHeaders().set("Location", url() + "/elsewhere");
            x.sendResponseHeaders(res.status(), out.length == 0 ? -1 : out.length);
            if (out.length > 0) x.getResponseBody().write(out);
            x.close();
        });
        server.start();
    }

    String url() { return "http://127.0.0.1:" + server.getAddress().getPort(); }

    Req last() { return requests.get(requests.size() - 1); }

    static void sleep(long millis) {
        try {
            Thread.sleep(millis);
        } catch (InterruptedException e) {
            Thread.currentThread().interrupt();
        }
    }

    @Override public void close() {
        server.stop(0);
        pool.shutdownNow();
    }
}
