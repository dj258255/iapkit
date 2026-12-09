// 구독 요금제(스토어가 준 가격·주기).
import type { IapKit } from './kit';
import type { StoreProduct } from './store';

/** 구독 요금제 하나. 구글은 구독 상품 하나에 요금제가 여럿이라 상품 ID만으로는 구분되지 않는다 */
export interface IapPlan {
  product: StoreProduct;
  /** 결제 주기: month, year. 월·연이 아니면 요금제로 만들지 않는다 */
  period: 'month' | 'year';
  /** 구글 요금제(base plan) ID. 애플은 빈 값 */
  planId: string;
  /** 구글 제안 토큰(구매에 싣는다). 애플은 없음 */
  offerToken?: string;
  /** 스토어가 준 가격 문자열 */
  price: string;
}

/** 구글이 주는 결제 주기(ISO 8601: P1M, P1Y)를 month, year로. 그 밖은 빈 값 */
export function iapPeriodOf(iso: string): 'month' | 'year' | '' {
  switch (iso) {
    case 'P1M':
      return 'month';
    case 'P1Y':
    case 'P12M':
      return 'year';
    default:
      return '';
  }
}

/** 스토어 상품에서 요금제를 읽는다. 구독이 아니거나 월·연이 아니면 빈 목록.
 * 구글: 할인·체험이 붙은 제안은 뺀다(기본 요금제만 판다). 가격이 달라지는 조건을 화면에 다 적을 수 없으면 팔지 않는다 */
export function iapPlansOf(product: StoreProduct): IapPlan[] {
  if (product.kind !== 'subscription') return [];
  const plans: IapPlan[] = [];
  if (product.google) {
    for (const offer of product.google.offers) {
      if (offer.offerId !== null || offer.phases.length !== 1) continue;
      const phase = offer.phases[offer.phases.length - 1]!;
      const period = iapPeriodOf(phase.billingPeriod);
      if (period === '') continue;
      plans.push({ product, period, planId: offer.basePlanId, offerToken: offer.offerToken, price: phase.formattedPrice });
    }
    return plans;
  }
  const p = product.apple?.subscriptionPeriod;
  if (!p || p.value !== 1) return [];
  if (p.unit === 'month') return [{ product, period: 'month', planId: '', price: product.price }];
  if (p.unit === 'year') return [{ product, period: 'year', planId: '', price: product.price }];
  return [];
}

/** 화면에 보일 주기(고지 문구 T1의 {주기}) */
export const iapPeriodLabel = (kit: IapKit, plan: IapPlan): string => kit.text(plan.period === 'year' ? 'period_year' : 'period_month');
export const iapPlanName = (kit: IapKit, plan: IapPlan): string => kit.text(plan.period === 'year' ? 'plan_year' : 'plan_month');
