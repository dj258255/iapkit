package io.github.dj258255.iapkit;

import io.github.dj258255.iapkit.store.StoreException;
import java.time.Duration;
import java.util.concurrent.ExecutionException;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;
import java.util.concurrent.Future;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.TimeoutException;
import java.util.function.Supplier;

/**
 * 스토어 호출의 제한 시간(Go판 iapStoreTimeout). 호출은 별도 스레드에서 돌고, 부른 쪽은 15초까지만 기다린다.
 * 넘기면 {@link StoreException.Type#UNAVAILABLE}이다(결과를 모른다). 스레드에 인터럽트를 보내지만 소켓을 읽는 중이면
 * 호출은 어댑터의 연결·읽기 제한 시간까지 뒤에서 계속될 수 있다.
 * <ul>
 *   <li>{@link #call}: 조회. 부른 스레드가 인터럽트되면 그만 기다린다</li>
 *   <li>{@link #detached}: 확인·환불·연장. 부른 스레드의 인터럽트(요청 취소, 서버 끄기)와 떼어 끝까지 기다린다</li>
 * </ul>
 */
final class IapStoreCalls {
    static final Duration TIMEOUT = Duration.ofSeconds(15);

    private static final ExecutorService POOL = Executors.newCachedThreadPool(r -> {
        Thread t = new Thread(r, "iapkit-store-call");
        t.setDaemon(true);
        return t;
    });

    /** 시험이 줄인다 */
    volatile Duration timeout = TIMEOUT;

    <T> T call(String what, Supplier<T> body) { return await(what, body, timeout, false); }

    /** 목록 조회(알림 이력, 환불 목록)는 여러 쪽을 받아서 두 배를 준다(Go판과 같다) */
    <T> T callList(String what, Supplier<T> body) { return await(what, body, timeout.multipliedBy(2), false); }

    <T> T detached(String what, Supplier<T> body) { return await(what, body, timeout, true); }

    void detached(String what, Runnable body) {
        detached(what, () -> {
            body.run();
            return null;
        });
    }

    /**
     * 스토어가 이미 처리한 일을 DB에 적는 동안 인터럽트 표시를 내렸다가 되돌린다(Go판 context.WithoutCancel).
     * 표시가 있으면 커넥션 풀이 연결을 내주지 않아 기록이 빠진다.
     */
    static void uninterrupted(Runnable record) {
        boolean interrupted = Thread.interrupted();
        try {
            record.run();
        } finally {
            if (interrupted) Thread.currentThread().interrupt();
        }
    }

    private static <T> T await(String what, Supplier<T> body, Duration limit, boolean detached) {
        Future<T> f = POOL.submit(body::get);
        boolean interrupted = false;
        long end = System.nanoTime() + limit.toNanos();
        try {
            while (true) {
                try {
                    return f.get(end - System.nanoTime(), TimeUnit.NANOSECONDS);
                } catch (InterruptedException e) {
                    interrupted = true;
                    if (!detached) {
                        f.cancel(true);
                        throw new StoreException(StoreException.Type.UNAVAILABLE, "store " + what + ": interrupted", e);
                    }
                } catch (TimeoutException e) {
                    f.cancel(true);
                    throw new StoreException(StoreException.Type.UNAVAILABLE, "store " + what + ": no answer in " + limit.toMillis() + "ms", e);
                } catch (ExecutionException e) {
                    // 어댑터가 던진 예외를 그대로 올린다(종류로 가르는 곳이 있다)
                    if (e.getCause() instanceof RuntimeException r) throw r;
                    if (e.getCause() instanceof Error err) throw err;
                    throw new IllegalStateException(e.getCause());
                }
            }
        } finally {
            if (interrupted) Thread.currentThread().interrupt();
        }
    }
}
