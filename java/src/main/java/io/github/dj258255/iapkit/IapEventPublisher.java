package io.github.dj258255.iapkit;

import java.util.List;

/**
 * 이벤트 묶음을 밖으로 낸다(Go판 EventPublisher, docs/msa.md 4.3). 핵심 라이브러리는 Kafka를 모른다.
 * 이것을 구현한 쪽(iapkit-kafka 모듈의 IapKafkaPublisher)을 {@link IapPublisher} 빈으로 끼운다.
 */
@FunctionalInterface
public interface IapEventPublisher {
    /**
     * events를 주어진 순서대로 낸다. 모두 받아들여졌을 때만 정상으로 돌아온다.
     * 일부만 나가고 예외를 던져도 된다: 키트가 같은 묶음을 처음부터 다시 낸다(최소 한 번). 받는 쪽은 이벤트 id로 거른다.
     */
    void publish(List<IapEvents.Event> events) throws Exception;
}
