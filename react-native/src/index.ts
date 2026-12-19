// iapkit-react-native: 앱 안 결제 키트의 앱 쪽(TypeScript). 핵심은 React Native에 의존하지 않는다.
import { EntitlementStore } from './entitlements';
import { IapKit, type IapConfig } from './kit';
import { fetchIapNotices, fetchIapPurchases, markIapNoticesRead, type IapHistoryItem, type IapNotice } from './notices';
import { IapPayments } from './payment-path';
import { IapService, type IapServiceOptions } from './service';
import { IapWebBilling } from './web-billing';
import { IapWebPay } from './web-pay';

export * from './kit';
export * from './store';
export * from './plan';
export * from './entitlements';
export * from './notices';
export * from './service';
export * from './web-pay';
export * from './web-billing';
export * from './payment-path';

/** 키트 한 벌: 설정, 권한 사본, 결제 서비스. 앱을 켤 때 한 번 만든다 */
export interface Iap {
  kit: IapKit;
  entitlements: EntitlementStore;
  service: IapService;
  /** 스토어 밖 결제(웹 결제창). 서버에 web_payments 모듈과 PG가 있어야 한다 */
  webPay: IapWebPay;
  /** 정기 결제(빌링키). 서버에 IAP_BILLING_KEYS와 빌링키를 다루는 PG가 있어야 한다 */
  webBilling: IapWebBilling;
  /** 지역별 결제 경로 훅. payments.chooser에 앱의 판단 함수를 넣는다 */
  payments: IapPayments;
  fetchNotices(): Promise<IapNotice[] | null>;
  markNoticesRead(ids?: number[]): Promise<void>;
  fetchPurchases(): Promise<IapHistoryItem[]>;
}

export function createIap(config: IapConfig, options: IapServiceOptions = {}): Iap {
  const kit = new IapKit(config);
  const entitlements = new EntitlementStore(kit, options.now);
  const service = new IapService(kit, entitlements, options);
  return {
    kit,
    entitlements,
    service,
    webPay: new IapWebPay(kit, entitlements, options.now),
    webBilling: new IapWebBilling(kit, entitlements),
    payments: new IapPayments(entitlements, service),
    fetchNotices: () => fetchIapNotices(kit),
    markNoticesRead: (ids) => markIapNoticesRead(kit, entitlements, ids),
    fetchPurchases: () => fetchIapPurchases(kit),
  };
}
