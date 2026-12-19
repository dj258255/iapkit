// 지역별 결제 안내 훅(spec.md 16.22). Flutter판 lib/src/payment_path.dart와 같다.
// 앱 안 결제와 스토어 밖 결제(웹 결제, 애플 외부 구매, 구글 대체 결제) 중 어느 것을 보일지는 앱이 정한다.
// 키트는 판단에 쓸 값(플랫폼, 스토어 나라, 웹으로 파는 금액)을 모아 앱의 함수에 넘기고,
// 고를 수 없는 답(웹으로 팔지 않는 상품, 플랫폼이 맞지 않는 외부 결제)은 앱 안 결제로 돌린다. 화면은 앱이 만든다.
import type { EntitlementStore, IapWebOffer } from './entitlements';
import type { IapService } from './service';

/**
 * 결제 경로
 * - store: 앱 안 결제(App Store · Google Play)
 * - web: 웹 결제(PG)
 * - appleExternal: 애플 외부 구매 권한으로 안내하는 웹 결제(iOS). sendAppleExternalToken → checkout({ externalPurchaseId })
 * - googleExternal: 구글 대체 결제 · 외부 혜택으로 안내하는 웹 결제(Android). checkout({ googleExternalToken })
 */
export type IapPaymentPath = 'store' | 'web' | 'appleExternal' | 'googleExternal';

/** 앱이 고른 결제 경로. 스토어 밖 경로면 어느 PG(route)로 팔지도 고른다. offer는 choose가 채운다 */
export interface IapPaymentChoice {
  path: IapPaymentPath;
  route?: string;
  offer?: IapWebOffer;
}

export interface IapPaymentContext {
  productId: string;
  platform: 'ios' | 'android' | 'other';
  /** 스토어 계정의 나라(대문자). iOS는 ISO 3166-1 세 글자(KOR), Android는 두 글자(KR). 모르면 빈 값 */
  storefront: string;
  /** 이 상품을 웹으로 파는 PG와 금액. 비면 스토어 밖 경로를 고를 수 없다 */
  webOffers: readonly IapWebOffer[];
}

/** 앱의 판단 함수. 사용자의 선택을 미리 정해 두는 데 쓰지 않는다(선택 화면을 보일지, 무엇을 먼저 보일지는 앱과 각 스토어 규칙의 일) */
export type IapPaymentChooser = (context: IapPaymentContext) => IapPaymentChoice | Promise<IapPaymentChoice>;

const store: IapPaymentChoice = { path: 'store' };

export class IapPayments {
  /** 앱의 판단 함수. 없으면 늘 앱 안 결제다 */
  chooser: IapPaymentChooser | null = null;

  constructor(
    private readonly entitlements: EntitlementStore,
    private readonly service: Pick<IapService, 'storefront'>,
  ) {}

  /**
   * 이 상품을 어느 경로로 팔지 앱의 함수에 묻는다. 고를 수 없는 답은 앱 안 결제로 돌린다:
   * 웹으로 팔지 않는 상품 · PG, iOS가 아닌 기기의 애플 외부 구매, Android가 아닌 기기의 구글 대체 결제
   */
  async choose(productId: string): Promise<IapPaymentChoice> {
    const c = this.chooser;
    if (!c) return store;
    const offers = this.entitlements.webOffers.filter((o) => o.productId === productId);
    const sf = await this.service.storefront().catch(() => null);
    const platform = sf?.route === 'apple' ? 'ios' : sf?.route === 'google' ? 'android' : 'other';
    const got = await c({ productId, platform, storefront: sf?.country ?? '', webOffers: offers });
    if (got.path === 'store') return store;
    if ((got.path === 'appleExternal' && platform !== 'ios') || (got.path === 'googleExternal' && platform !== 'android')) return store;
    const offer = offers.find((o) => o.route === got.route);
    return offer ? { path: got.path, route: got.route, offer } : store;
  }
}
