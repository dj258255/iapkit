package io.github.dj258255.iapkit;

import io.github.dj258255.iapkit.store.IapProber;
import io.github.dj258255.iapkit.store.IapStore;
import java.time.Duration;
import java.util.Map;
import org.slf4j.Logger;
import org.slf4j.LoggerFactory;

/**
 * 알림 연결 시험(Go판 probe.go). 지급에는 관여하지 않는다. 실패하면 경보(iap alert:)와 /admin/iap/stats의
 * notificationProbeProblems로 알릴 뿐이다. 상태는 서버 메모리에 둔다. 서버가 다시 뜨면 처음부터 다시 시험한다.
 */
class IapProbe {
    private static final Logger log = LoggerFactory.getLogger(IapProbe.class);
    /** 서버를 켠 뒤 처음 시험할 때까지. 배포 직후에는 새·옛 서버가 겹치니 조금 기다린다 */
    static final Duration FIRST = Duration.ofMinutes(10);
    /** 성공한 뒤 다음 시험까지 */
    static final Duration EVERY = Duration.ofHours(24);
    /** 실패한 뒤 다음 시험까지. 고치면 한 시간 안에 경보가 사라진다 */
    static final Duration RETRY = Duration.ofHours(1);
    /** 요청한 뒤 결과를 묻기까지, 그리고 다시 해 보기까지 */
    static final Duration WAIT = Duration.ofMinutes(1);
    /** 통신이 한 번 끊긴 것으로 경보를 내지 않게 요청과 결과 묻기를 몇 번까지 해 보는지 */
    static final int REQUEST_TRIES = 2, RESULT_TRIES = 3;

    private final IapService svc;

    IapProbe(IapService svc) { this.svc = svc; }

    /** problem이 빈 문자열이면 통과. skipped는 아직 시험할 수 없는 스토어(문제가 아니다) */
    record Outcome(String problem, boolean skipped) {
        static final Outcome OK = new Outcome("", false);
        static final Outcome SKIPPED = new Outcome("", true);

        static Outcome problem(String why) { return new Outcome(why, false); }
    }

    /** 인터럽트될 때까지 시험을 되풀이한다 */
    void loop(Duration first, Duration every, Duration retry, Duration wait) {
        Duration next = first;
        while (pause(next)) {
            next = once(wait) ? every : retry;
        }
    }

    /** 시험할 수 있는 스토어마다 한 번 시험하고 결과를 적는다. 모두 통과했으면(또는 아직 시험할 수 없으면) true */
    boolean once(Duration wait) {
        boolean all = true;
        for (Map.Entry<String, IapStore> e : svc.stores.entrySet()) {
            String route = e.getKey();
            if (!(e.getValue() instanceof IapProber prober)) continue;
            Outcome o;
            try {
                o = probe(prober, wait);
            } catch (Throwable t) {
                // 조용히 지나가면 시험이 죽은 것을 아무도 모른다. 그 스토어의 문제로 적는다
                log.warn("iap probe panic: {}", t.toString());
                o = Outcome.problem("probe panicked");
            }
            if (Thread.currentThread().isInterrupted()) return false; // 서버가 내려가는 중이다. 결과를 적지 않는다
            if (o.problem().isEmpty()) {
                svc.probeProblems.remove(route);
            } else {
                svc.probeProblems.put(route, o.problem());
                all = false;
            }
            if (o.skipped()) log.info("iap probe skipped: route={} (store API not available yet, app not released?)", route);
            else if (o.problem().isEmpty()) log.info("iap probe ok: route={}", route);
            else log.warn("iap probe failed: route={} problem={}", route, o.problem());
        }
        return all;
    }

    /** 스토어 하나를 시험한다. 이유에는 정해진 문구와 스토어의 결과 값만 넣는다. 스토어 오류 원문은 로그에만 남긴다(운영자 통계로 나가는 값이라) */
    Outcome probe(IapProber prober, Duration wait) {
        String token;
        for (int i = 1; ; i++) {
            try {
                token = svc.calls.call("probe", prober::probe);
                break;
            } catch (IapProber.NotReadyException e) {
                return Outcome.SKIPPED;
            } catch (RuntimeException e) {
                log.warn("iap probe request failed (try {}): {}", i, e.toString());
            }
            if (i == REQUEST_TRIES) {
                return Outcome.problem("request failed (notification URL not set in the store console, store API key wrong, or the store API is down)");
            }
            if (!pause(wait)) return Outcome.problem("interrupted");
        }
        // 스토어가 보내 볼 시간을 주고 묻는다. 아직이거나 묻기가 실패하면 다시 기다린다
        boolean failed = false;
        String asked = token;
        for (int i = 1; i <= RESULT_TRIES; i++) {
            if (!pause(wait)) return Outcome.problem("interrupted");
            try {
                IapProber.ProbeResult r = svc.calls.call("probe status", () -> prober.probeResult(asked));
                failed = false;
                if (r.sent()) return r.ok() ? Outcome.OK : Outcome.problem("delivery " + resultName(r.result()));
            } catch (RuntimeException e) {
                failed = true;
                log.warn("iap probe status failed (try {}): {}", i, e.toString());
            }
        }
        return Outcome.problem(failed ? "status check failed" : "no delivery attempt recorded");
    }

    /** 기다린다. 인터럽트되면 표시를 남기고 false */
    private static boolean pause(Duration d) {
        try {
            Thread.sleep(d.toMillis());
            return !Thread.currentThread().isInterrupted();
        } catch (InterruptedException e) {
            Thread.currentThread().interrupt();
            return false;
        }
    }

    /** 스토어가 준 결과 값을 그대로 내보내도 되는 모양으로 줄인다(대문자·숫자·밑줄, 40자) */
    static String resultName(String result) {
        String out = result == null ? "" : result.replaceAll("[^A-Z0-9_]", "");
        if (out.length() > 40) out = out.substring(0, 40);
        return out.isEmpty() ? "UNKNOWN" : out;
    }
}
