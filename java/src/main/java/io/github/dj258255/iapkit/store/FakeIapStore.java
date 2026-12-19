package io.github.dj258255.iapkit.store;

import java.time.Duration;
import java.util.ArrayList;
import java.util.List;
import java.util.Map;
import java.util.concurrent.ConcurrentHashMap;
import java.util.concurrent.CopyOnWriteArrayList;

/** 시험용 스토어. 스토어에 "있는" 거래를 미리 넣어 두고 쓴다. 스레드에 안전하다. */
public class FakeIapStore implements IapStore, IapNoticeParser, IapNoticeHistory, IapVoidedLister, IapExtender {
    private final String route;
    private final String appId;
    /** Ref.id → 거래 */
    public final Map<String, Purchase> purchases = new ConcurrentHashMap<>();
    /** 값이 있으면 조회가 항상 이 오류로 실패한다(통신 장애 흉내) */
    public volatile RuntimeException lookupError;
    /** 값이 있으면 confirm이 실패한다 */
    public volatile RuntimeException confirmError;
    /** 참이면 confirm이 실패하면서 거래를 확인·소비된 것으로 바꾼다(다른 쪽이 먼저 소비한 경쟁 흉내, 구글은 400 productNotOwnedByUser) */
    public volatile boolean loseRace;
    /** confirm이 불린 Ref.id, 순서대로 */
    public final List<String> confirmed = new CopyOnWriteArrayList<>();
    /** noticeHistory가 돌려줄 알림 */
    public final List<Notice> history = new CopyOnWriteArrayList<>();
    /** voided가 돌려줄 목록 */
    public final List<VoidedPurchase> voidedList = new CopyOnWriteArrayList<>();
    /** 값이 있으면 목록 조회(이력, 환불 목록)가 이 오류로 실패한다 */
    public volatile RuntimeException listError;
    /** 값이 있으면 extend가 이 오류로 실패한다(스토어 거절 흉내) */
    public volatile RuntimeException extendError;
    /** 참이면 extend가 구독은 늘려 놓고 오류를 던진다(스토어는 처리했는데 응답을 못 받은 경우 흉내). 한 번 쓰고 꺼진다 */
    public volatile boolean extendLost;
    /** extend가 성공한 "원 거래 ID+날수", 순서대로 */
    public final List<String> extended = new CopyOnWriteArrayList<>();
    /** 목록 조회가 불린 횟수 */
    public final java.util.concurrent.atomic.AtomicInteger listCalls = new java.util.concurrent.atomic.AtomicInteger();
    /** lookup·subscription이 불린 횟수 */
    public final java.util.concurrent.atomic.AtomicInteger lookups = new java.util.concurrent.atomic.AtomicInteger();
    /** 조회가 이만큼 걸린다(느린 스토어, 동시 제출 시험용) */
    public volatile Duration delay = Duration.ZERO;

    public FakeIapStore(String route, String appId) {
        this.route = route;
        this.appId = appId;
    }

    @Override public String route() { return route; }

    @Override public String appId() { return appId; }

    /** 증거를 그대로 조회 대상으로 쓴다. "forged"로 시작하면 서명이 틀린 것으로 본다. */
    @Override
    public Ref verify(Kind kind, String proof) {
        if (proof == null || proof.isEmpty() || proof.startsWith("forged")) {
            throw new StoreException(StoreException.Type.BAD_PROOF, "fake: bad proof");
        }
        return new Ref(kind, proof);
    }

    private void slow() {
        Duration d = delay;
        if (d.isZero()) return;
        try {
            Thread.sleep(d.toMillis());
        } catch (InterruptedException e) {
            Thread.currentThread().interrupt();
            throw new StoreException(StoreException.Type.UNAVAILABLE, "interrupted", e);
        }
    }

    @Override
    public Purchase lookup(Ref ref) {
        lookups.incrementAndGet();
        slow();
        if (lookupError != null) throw lookupError;
        Purchase p = purchases.get(ref.id());
        if (p == null) throw new StoreException(StoreException.Type.NOT_FOUND, "fake " + ref.id());
        return p.copy();
    }

    /** purchases에서 원 거래 ID가 같은 것 중 만료가 가장 늦은 것 */
    @Override
    public Purchase subscription(String originalId) {
        lookups.incrementAndGet();
        slow();
        if (lookupError != null) throw lookupError;
        Purchase best = null;
        for (Purchase p : purchases.values()) {
            if (!p.originalTransactionId.equals(originalId)) continue;
            if (best == null || (p.expiresAt != null && (best.expiresAt == null || p.expiresAt.isAfter(best.expiresAt)))) best = p;
        }
        if (best == null) throw new StoreException(StoreException.Type.NOT_FOUND, "fake subscription " + originalId);
        return best.copy();
    }

    @Override
    public void confirm(Ref ref, String productId, boolean consume) {
        if (confirmError != null) throw confirmError;
        if (loseRace) {
            Purchase p = purchases.get(ref.id());
            if (p != null) {
                p.acknowledged = true;
                p.consumed = true;
            }
            throw new RuntimeException("400 productNotOwnedByUser");
        }
        confirmed.add(ref.id());
    }

    /**
     * 본문을 JSON으로 읽는다: {"id","type","targetKind","targetId","originalId","orderId","test","voided"}.
     * {"bad":"signature"}는 서명 확인 실패(일반 예외), {"app":"other"}는 다른 앱, 읽을 수 없는 본문은 형식 오류.
     */
    @Override
    public Notice parseNotice(byte[] body) {
        com.fasterxml.jackson.databind.JsonNode n;
        try {
            n = new com.fasterxml.jackson.databind.ObjectMapper().readTree(body);
        } catch (java.io.IOException e) {
            throw new StoreException(StoreException.Type.BAD_NOTICE, "fake notice");
        }
        if (n == null || !n.isObject()) throw new StoreException(StoreException.Type.BAD_NOTICE, "fake notice");
        if (n.has("bad")) throw new IllegalStateException("fake notice signature check failed");
        if (n.has("app")) throw new StoreException(StoreException.Type.WRONG_APP, "fake notice");
        if (!n.hasNonNull("id")) throw new StoreException(StoreException.Type.BAD_NOTICE, "fake notice");
        Ref target = n.hasNonNull("targetId") ? new Ref(Kind.of(n.get("targetKind").asText()), n.get("targetId").asText()) : null;
        return new Notice(route, n.get("id").asText(), n.path("type").asText(""), Env.PRODUCTION, java.time.Instant.now(), n.path("test").asBoolean(false),
                target, n.path("originalId").asText(""), n.path("orderId").asText(""), n.path("voided").asBoolean(false));
    }

    @Override
    public History noticeHistory(java.time.Instant since) {
        listCalls.incrementAndGet();
        if (listError != null) throw listError;
        List<PastNotice> out = new ArrayList<>();
        for (Notice n : history) {
            try {
                out.add(new PastNotice(n, new com.fasterxml.jackson.databind.ObjectMapper().writeValueAsString(java.util.Map.of("id", n.id()))));
            } catch (com.fasterxml.jackson.core.JsonProcessingException e) {
                throw new IllegalStateException(e);
            }
        }
        return new History(out, 0);
    }

    @Override
    public List<VoidedPurchase> voided(java.time.Instant since) {
        listCalls.incrementAndGet();
        if (listError != null) throw listError;
        return new ArrayList<>(voidedList);
    }

    /** 그 구독의 거래들의 만료일을 days일 늘린다 */
    @Override
    public synchronized void extend(String originalId, int days, String requestId) {
        if (extendError != null) throw extendError;
        boolean found = false;
        for (Purchase p : purchases.values()) {
            if (p.originalTransactionId.equals(originalId) && p.expiresAt != null) {
                p.expiresAt = p.expiresAt.plus(days, java.time.temporal.ChronoUnit.DAYS);
                found = true;
            }
        }
        if (!found) throw new StoreException(StoreException.Type.NOT_FOUND, "fake extend " + originalId);
        if (extendLost) {
            extendLost = false;
            throw new StoreException(StoreException.Type.UNAVAILABLE, "fake extend: 응답을 받지 못함");
        }
        extended.add(originalId + "+" + days);
    }

    /** 환불할 수 있는 스토어(구글)를 흉내 낸다. */
    public static class Refundable extends FakeIapStore implements IapRefunder {
        public final List<String> refunded = new ArrayList<>();
        public volatile RuntimeException refundError;

        public Refundable(String route, String appId) { super(route, appId); }

        @Override
        public synchronized void refund(String orderId) {
            if (refundError != null) throw refundError;
            if (orderId == null || orderId.isEmpty()) throw new StoreException(StoreException.Type.UNAVAILABLE, "fake: no order id");
            refunded.add(orderId);
        }
    }
}
