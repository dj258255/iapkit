package io.github.dj258255.iapkit;

import java.util.List;

/** 앱이 파는 것 전부. 스토어 콘솔에 만든 상품 ID와 글자까지 같아야 한다(가격은 스토어에만 있다). */
public record IapCatalog(List<Subscription> subscriptions, List<OneTime> oneTimes, List<Plan> plans) {
    public IapCatalog {
        subscriptions = subscriptions == null ? List.of() : List.copyOf(subscriptions);
        oneTimes = oneTimes == null ? List.of() : List.copyOf(oneTimes);
        plans = plans == null ? List.of() : List.copyOf(plans);
    }

    public static IapCatalog empty() { return new IapCatalog(null, null, null); }

    /** 구독 상품. entitlement는 이 구독이 켜는 권한 이름(뜻은 앱이 정한다) */
    public record Subscription(String route, String productId, String entitlement) {}

    /** 한 번 사는 상품. 사면 대상에 units만큼 더한다 */
    public record OneTime(String route, String productId, int units) {}

    /** 구독 요금제의 결제 주기("month" 또는 "year"). 애플은 planId가 빈 값, 구글은 base plan ID */
    public record Plan(String route, String productId, String planId, String period) {}
}
