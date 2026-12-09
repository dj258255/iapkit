// iapkit-react-native: 앱 안 결제 키트의 앱 쪽(TypeScript). 핵심은 React Native에 의존하지 않는다.
import { EntitlementStore } from './entitlements';
import { IapKit, type IapConfig } from './kit';
import { fetchIapNotices, fetchIapPurchases, markIapNoticesRead, type IapHistoryItem, type IapNotice } from './notices';
import { IapService, type IapServiceOptions } from './service';

export * from './kit';
export * from './store';
export * from './plan';
export * from './entitlements';
export * from './notices';
export * from './service';

/** 키트 한 벌: 설정, 권한 사본, 결제 서비스. 앱을 켤 때 한 번 만든다 */
export interface Iap {
  kit: IapKit;
  entitlements: EntitlementStore;
  service: IapService;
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
    fetchNotices: () => fetchIapNotices(kit),
    markNoticesRead: (ids) => markIapNoticesRead(kit, entitlements, ids),
    fetchPurchases: () => fetchIapPurchases(kit),
  };
}
