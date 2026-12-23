package io.github.dj258255.iapkit;

import com.fasterxml.jackson.databind.JsonNode;
import com.fasterxml.jackson.databind.ObjectMapper;
import com.sun.net.httpserver.HttpServer;
import java.io.IOException;
import java.net.InetSocketAddress;
import java.nio.charset.StandardCharsets;
import java.util.ArrayList;
import java.util.Base64;
import java.util.List;

/** 시험용 웹훅 받는 쪽(Go판 whReceiver). 서명과 시각을 확인하고 받은 이벤트를 모은다. fail이 0보다 크면 그만큼 500으로 답한다 */
final class WebhookReceiver {
    record Got(String id, String user, String reason, String body) {}

    final HttpServer server;
    final String secret;
    final String url;
    private final List<Got> got = new ArrayList<>();
    private final List<String> problems = new ArrayList<>();
    private int fail;
    private int status = 204;
    private volatile boolean stall;

    private WebhookReceiver(HttpServer server, String secret) {
        this.server = server;
        this.secret = secret;
        this.url = "http://127.0.0.1:" + server.getAddress().getPort() + "/hook";
    }

    static String secret(int n) {
        byte[] k = new byte[32];
        java.util.Arrays.fill(k, (byte) n);
        return "whsec_" + Base64.getEncoder().encodeToString(k);
    }

    static WebhookReceiver start(String secret) {
        try {
            HttpServer s = HttpServer.create(new InetSocketAddress("127.0.0.1", 0), 0);
            WebhookReceiver r = new WebhookReceiver(s, secret);
            s.createContext("/", r::handle);
            s.setExecutor(java.util.concurrent.Executors.newCachedThreadPool(run -> {
                Thread t = new Thread(run);
                t.setDaemon(true);
                return t;
            }));
            s.start();
            return r;
        } catch (IOException e) {
            throw new IllegalStateException(e);
        }
    }

    void stop() { server.stop(0); }

    synchronized void failNext(int n) { fail = n; }

    /** true면 헤더를 보내고 본문을 끝내지 않은 채 멈춘다 */
    void stallBody(boolean v) { stall = v; }

    synchronized void answer(int code) { status = code; }

    synchronized List<String> problems() { return List.copyOf(problems); }

    private void handle(com.sun.net.httpserver.HttpExchange ex) throws IOException {
        byte[] body = ex.getRequestBody().readAllBytes();
        String id = ex.getRequestHeaders().getFirst("webhook-id");
        String ts = ex.getRequestHeaders().getFirst("webhook-timestamp");
        String sigs = ex.getRequestHeaders().getFirst("webhook-signature");
        int code;
        synchronized (this) {
            boolean ok = false;
            try {
                long n = Long.parseLong(ts);
                String want = IapWebhooks.sign(secret, id, n, body);
                for (String s : sigs.split(" ")) ok = ok || s.equals(want);
                ok = ok && Math.abs(System.currentTimeMillis() / 1000 - n) < 300;
            } catch (RuntimeException e) {
                ok = false;
            }
            JsonNode p = null;
            try {
                p = new ObjectMapper().readTree(body);
            } catch (IOException e) {
                problems.add("본문 " + new String(body, StandardCharsets.UTF_8));
            }
            if (!ok) problems.add("서명이나 시각이 틀림: " + sigs);
            if (p == null || !"entitlements.changed".equals(p.path("type").asText()) || !id.equals(p.path("data").path("id").asText())) problems.add("본문 " + new String(body, StandardCharsets.UTF_8));
            if (!ok) {
                code = 400;
            } else if (fail > 0) {
                fail--;
                code = 500;
            } else {
                code = status;
                if (p != null) got.add(new Got(id, p.path("data").path("userId").asText(), p.path("data").path("reason").asText(), new String(body, StandardCharsets.UTF_8)));
            }
        }
        if (stall) {
            ex.sendResponseHeaders(code, 1000); // 1000바이트를 약속하고 보내지 않는다
            ex.getResponseBody().write('x');
            ex.getResponseBody().flush();
            try {
                Thread.sleep(20_000);
            } catch (InterruptedException ignored) {
                // 시험이 끝남
            }
            ex.close();
            return;
        }
        ex.sendResponseHeaders(code, -1);
        ex.close();
    }

    /** 한 사용자의 받은 이벤트(같은 스키마의 다른 시험이 남긴 이벤트는 거른다) */
    synchronized List<Got> of(long user) {
        List<Got> out = new ArrayList<>();
        for (Got g : got) if (g.user().equals(Long.toString(user))) out.add(g);
        return out;
    }
}
