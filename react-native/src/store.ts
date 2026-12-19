// 스토어(App Store, Google Play)와 닿는 부분의 인터페이스. 핵심 로직은 이것만 보고, 어느 결제 라이브러리를 쓰는지 모른다.
// 실제 구현은 adapters/ 아래. 시험에서는 가짜 구현을 넣는다.

/** 서버의 route 값 */
export type StoreRoute = 'apple' | 'google';

/** 구글 구독 제안(offer) 한 줄. 구독 상품 하나에 요금제(base plan)와 제안이 여럿 달린다 */
export interface StoreOffer {
  basePlanId: string;
  /** 할인·체험 제안이면 그 ID, 기본 요금제면 null */
  offerId: string | null;
  /** 구매에 실어야 하는 제안 토큰 */
  offerToken: string;
  /** 요금 단계. 체험·할인이 붙으면 둘 이상 */
  phases: { billingPeriod: string; formattedPrice: string }[];
}

export interface StoreProduct {
  productId: string;
  kind: 'subscription' | 'product';
  /** 스토어가 준 가격 문자열(앱은 계산하지 않고 그대로 보인다). 구글 구독은 제안마다 다르다 */
  price: string;
  apple?: { subscriptionPeriod?: { unit: 'day' | 'week' | 'month' | 'year'; value: number } };
  google?: { offers: StoreOffer[] };
  /** 어댑터가 구매 때 다시 쓰려고 들고 있는 원본 */
  raw?: unknown;
}

/** 끝나지 않은 거래나 구매 결과 한 건 */
export interface StoreTransaction {
  productId: string;
  /** 서버에 내는 구매 증거: 애플은 StoreKit 2의 서명된 거래(JWS), 구글은 구매 토큰 */
  proof: string;
  /** 스토어가 준 거래 시각(밀리초). 모르면 비운다. 방금 결제한 거래인지 가릴 때만 쓴다 */
  purchasedAt?: number | null;
  /** 앱이 스토어 거래를 끝내야 하는지(애플). 구글은 서버가 확인한다 */
  needsFinish?: boolean;
  /** 어댑터가 거래를 끝낼 때 다시 쓰는 원본 */
  handle?: unknown;
}

export type StoreEventStatus = 'purchased' | 'restored' | 'pending' | 'canceled' | 'error';

export interface StoreEvent extends StoreTransaction {
  status: StoreEventStatus;
  /** 오류일 때: 스토어가 "이미 가진 상품"으로 거절했는지(구글 ITEM_ALREADY_OWNED) */
  alreadyOwned?: boolean;
}

export interface StorePurchaseRequest {
  product: StoreProduct;
  /** 구독이면 고른 요금제의 제안 토큰과 요금제 ID */
  offerToken?: string;
  basePlanId?: string;
  /** 계정 연결 값(애플 appAccountToken, 구글 obfuscatedAccountId) */
  accountToken: string;
  /** 한 번 사는 상품인지 */
  consumable: boolean;
}

/** 같은 상품에 끝내지 않은 거래가 있어 스토어가 새 결제를 받지 않는다(Flutter의 storekit_duplicate_product_object) */
export class StoreUnfinishedExistsError extends Error {
  constructor() {
    super('unfinished transaction exists');
    this.name = 'StoreUnfinishedExistsError';
  }
}

export interface StoreAdapter {
  readonly route: StoreRoute;
  /** 스토어에 연결할 수 있는지 */
  isAvailable(): Promise<boolean>;
  queryProducts(items: { productId: string; kind: 'subscription' | 'product' }[]): Promise<StoreProduct[]>;
  /** 결제창을 띄운다. 띄우지 못하면 false. 결과는 onEvent로 온다 */
  purchase(req: StorePurchaseRequest): Promise<boolean>;
  /** 구매 갱신 흐름(결제 완료, 대기, 취소, 오류, 복원). 해제 함수를 돌려준다 */
  onEvent(listener: (e: StoreEvent) => void): () => void;
  /** 끝나지 않은 거래. 애플은 아직 finish하지 않은 것, 구글은 결제됐지만 확인(acknowledge)되지 않은 것 */
  getUnfinished(): Promise<StoreTransaction[]>;
  /** 스토어 거래를 끝낸다(애플만 부른다). 구글은 서버가 확인·소비하므로 부르지 않는다 */
  finish(tx: StoreTransaction): Promise<void>;
  /** 구매 복원. 결과는 status가 restored인 이벤트로 온다 */
  restore(accountToken: string): Promise<void>;
  /** 스토어의 구독 관리 화면 열기 */
  openManageSubscriptions(productId?: string): Promise<void>;
  /** 스토어 계정의 나라. 애플은 ISO 3166-1 세 글자(KOR), 구글은 두 글자(KR). 못 읽으면 빈 값 */
  countryCode?(): Promise<string>;
}
