// 앱이 키트에 넣는 것(서버 호출, 기기 저장소, 문구, 기본 대상)과 키트가 쓰는 오류.
import type { StoreAdapter } from './store';

/** 서버 호출. 성공하면 JSON 본문(본문이 없거나 202면 null), 실패하면 IapApiError를 던진다.
 * 로그인하지 않았거나 서버가 없는 빌드면 IapSignedOut을 던진다(키트는 "지금은 못 한다"로 보고 다음에 다시 한다) */
export type IapApi = (method: string, path: string, body?: unknown) => Promise<unknown>;

/** 로그인하지 않았거나 서버가 없는 빌드. 알림함은 이때 null을 돌려줘 앱이 기기 기준으로 알릴 수 있게 한다 */
export class IapSignedOut extends Error {
  constructor() {
    super('signed out');
    this.name = 'IapSignedOut';
  }
}

/** 서버가 준 오류 응답 {"error":{"code","message"}} */
export class IapApiError extends Error {
  constructor(
    readonly status: number,
    readonly code: string,
    message: string,
  ) {
    super(message);
    this.name = 'IapApiError';
  }
  override toString(): string {
    return `IapApiError(${this.status}, ${this.code})`;
  }
}

/** 기기 저장소(키·값 문자열). 결제 상태의 사본을 남겨 서버에 닿기 전에도 보인다 */
export interface IapStorage {
  get(key: string): Promise<string | null | undefined>;
  set(key: string, value: string): Promise<void>;
  remove(key: string): Promise<void>;
}

export interface IapConfig {
  /** 결제를 켠 빌드인지. 꺼져 있으면 키트는 아무 일도 하지 않는다(스토어 어댑터도 만들지 않는다) */
  enabled: boolean;
  api: IapApi;
  storage: IapStorage;
  /** 스토어 어댑터를 만드는 함수. 실제로 쓸 때 처음 부른다 */
  store: () => StoreAdapter;
  /** 앱이 바꾼 문구. 없는 키는 defaultMessages를 쓴다 */
  messages?: Record<string, string>;
  /** 기본 문구의 언어. 'ko'(기본) 또는 'en'. 모르는 값은 한국어 */
  locale?: string;
  /** 한 번 사는 상품을 대상 없이 살 때 쓸 대상. 대상이 없는 앱은 빈 값 그대로 둔다 */
  defaultTarget?: () => string;
}

export class IapKit {
  enabled: boolean;
  messages: Record<string, string>;
  locale: string;
  defaultTarget: () => string;
  readonly api: IapApi;
  readonly storage: IapStorage;
  readonly createStore: () => StoreAdapter;

  constructor(config: IapConfig) {
    this.enabled = config.enabled;
    this.api = config.api;
    this.storage = config.storage;
    this.createStore = config.store;
    this.messages = config.messages ?? {};
    this.locale = config.locale ?? 'ko';
    this.defaultTarget = config.defaultTarget ?? (() => '');
  }

  call(method: string, path: string, body?: unknown): Promise<unknown> {
    return this.api(method, path, body);
  }

  text(key: string): string {
    const bundle = this.locale.trim().toLowerCase() === 'en' ? defaultMessagesEn : defaultMessages;
    return this.messages[key] ?? bundle[key] ?? key;
  }
}

/** 키트가 사용자에게 보이는 기본 문구. 대상·수량을 모르는 말로 쓴다. 서버가 문구를 주는 오류(iap_cap_full 등)는 서버 문구를 그대로 보인다 */
export const defaultMessages: Record<string, string> = {
  start_failed: '결제를 시작하지 못했어요. 잠시 뒤 다시 시도해 주세요.',
  sales_paused: '지금은 구매할 수 없어요. 이미 구매한 것은 그대로 쓸 수 있어요.',
  pending: '결제가 끝나면 자동으로 반영돼요. 이 화면을 닫아도 돼요.',
  checking: '결제를 확인하고 있어요. 끝나면 자동으로 반영돼요.',
  not_paid: '결제가 이뤄지지 않았어요.',
  no_result: '결제 결과를 받지 못했어요. 결제했다면 잠시 뒤 반영돼요.',
  submit_failed: '구매를 확인하지 못했어요. 연결되면 이어서 확인해요. 안 되면 앱을 다시 켜 주세요.',
  restored: '구매를 복원했어요.',
  nothing_to_restore: '복원할 구매가 없어요.',
  restore_failed: '복원하지 못했어요. 잠시 뒤 다시 시도해 주세요.',
  expired: '구독 기간이 끝난 구매예요.',
  over_cap: '이미 더 살 수 없는 상태라 이번 결제는 반영하지 않았어요. 환불 안내는 알림에서 확인해 주세요.',
  unfinished_cleared: '끝나지 않은 지난 결제를 먼저 확인했어요. 반영된 내용을 확인한 뒤 필요하면 다시 결제해 주세요.',
  period_year: '매년',
  period_month: '매월',
  plan_year: '연간',
  plan_month: '월간',
  status_inactive: '이용하고 있지 않아요',
  status_check_payment: '결제 확인 필요',
  status_active: '이용 중',
  status_canceling: '해지 예약',
  unfinished_left: '지난 결제를 아직 확인하지 못해 새 결제를 시작할 수 없어요. 잠시 뒤 다시 시도해 주세요.',
  owned_elsewhere: '이 스토어 계정에 이미 있는 구매예요. 다른 계정에 연결된 구독이면 구매 복원으로 이 계정에 옮길 수 있어요.',
  waiting_deposit: '입금을 기다리고 있어요. 입금하면 자동으로 반영돼요.',
  already_entitled: '이미 이용 중이에요. 앱 안 결제와 웹 결제로 같은 것을 두 번 사지 않도록 결제하지 않았어요.',
  amount_mismatch: '결제 금액이 주문과 달라 결제를 진행하지 않았어요. 처음부터 다시 결제해 주세요.',
};

/** defaultMessages의 영어 묶음. 키는 같아야 한다(시험이 지킨다). config.locale = 'en'으로 고른다 */
export const defaultMessagesEn: Record<string, string> = {
  start_failed: 'Couldn\'t start the payment. Please try again in a moment.',
  sales_paused: 'Purchases are paused right now. What you already bought still works.',
  pending: 'It will be applied automatically once the payment completes. You can close this screen.',
  checking: 'Checking your payment. It will be applied automatically when done.',
  not_paid: 'The payment was not completed.',
  no_result: 'We didn\'t get the payment result. If you paid, it will be applied shortly.',
  submit_failed: 'Couldn\'t confirm the purchase. We\'ll keep checking once you\'re connected. If it doesn\'t go through, please reopen the app.',
  restored: 'Purchases restored.',
  nothing_to_restore: 'There are no purchases to restore.',
  restore_failed: 'Couldn\'t restore. Please try again in a moment.',
  expired: 'This purchase\'s subscription period has ended.',
  over_cap: 'You can\'t buy any more, so this payment was not applied. Check Notifications for refund information.',
  unfinished_cleared: 'We checked an unfinished earlier payment first. Check what was applied, then pay again if needed.',
  period_year: 'Yearly',
  period_month: 'Monthly',
  plan_year: 'Annual',
  plan_month: 'Monthly',
  status_inactive: 'Not subscribed',
  status_check_payment: 'Payment check needed',
  status_active: 'Active',
  status_canceling: 'Set to cancel',
  unfinished_left: 'We haven\'t confirmed an earlier payment yet, so you can\'t start a new one. Please try again in a moment.',
  owned_elsewhere: 'This store account already has this purchase. If the subscription is linked to another account, use Restore Purchases to move it here.',
  waiting_deposit: 'Waiting for your deposit. It will be applied automatically once it arrives.',
  already_entitled: "You already have this. We didn't charge you so you don't pay twice in the app and on the web.",
  amount_mismatch: "The amount didn't match the order, so we didn't charge you. Please start the payment again.",
};

/** 서버 응답을 보고 스토어 거래를 끝내도 되는지 정한다.
 * - 200: 지급했거나 전에 지급한 거래 → 끝낸다
 * - 409, 422: 환불됐거나 다른 계정·다른 앱의 구매. 다시 내도 결과가 같다 → 끝낸다
 * - 그 밖(결제 대기 202, 스토어 확인 실패 503, 요청이 많음 429, 통신 실패): 끝내지 않는다. 다시 낼 수 있어야 한다
 * - 증거를 확인할 수 없음(iap_bad_proof), 대상을 모름(iap_target_missing), 상품 테이블에 없음(iap_unknown_product): 끝내지 않는다 */
export function iapShouldFinish(status: number, code = ''): boolean {
  if (status === 200) return true;
  if (code === 'iap_bad_proof' || code === 'iap_target_missing' || code === 'iap_unknown_product') return false;
  return status === 409 || status === 422;
}
