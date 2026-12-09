import { describe, expect, test } from 'vitest';
import { createIap, iapPeriodLabel, iapPeriodOf, iapPlanName, iapPlansOf, type StoreOffer, type StoreProduct } from '../src';
import { memoryStorage } from './helpers';

const offer = (basePlanId: string, period: string, o: Partial<StoreOffer> = {}): StoreOffer => ({
  basePlanId, offerId: null, offerToken: `tok-${basePlanId}`, phases: [{ billingPeriod: period, formattedPrice: `p-${basePlanId}` }], ...o,
});
const google = (offers: StoreOffer[]): StoreProduct => ({ productId: 'pro', kind: 'subscription', price: '', google: { offers } });

describe('요금제 가려내기', () => {
  test('주기 변환: P1M, P1Y, P12M만', () => {
    expect([iapPeriodOf('P1M'), iapPeriodOf('P1Y'), iapPeriodOf('P12M'), iapPeriodOf('P1W'), iapPeriodOf('P3M'), iapPeriodOf('')]).toEqual(['month', 'year', 'year', '', '', '']);
  });

  test('구글: 기본 요금제만 팔고, 할인·체험이 붙은 제안과 월·연이 아닌 것은 뺀다', () => {
    const plans = iapPlansOf(
      google([
        offer('monthly', 'P1M'),
        offer('yearly', 'P1Y'),
        offer('monthly', 'P1M', { offerId: 'intro', offerToken: 'x' }), // 할인 제안
        offer('trial', 'P1M', { phases: [{ billingPeriod: 'P1W', formattedPrice: '0' }, { billingPeriod: 'P1M', formattedPrice: '9' }] }), // 단계 둘
        offer('weekly', 'P1W'),
      ]),
    );
    expect(plans.map((p) => [p.planId, p.period, p.offerToken, p.price])).toEqual([
      ['monthly', 'month', 'tok-monthly', 'p-monthly'],
      ['yearly', 'year', 'tok-yearly', 'p-yearly'],
    ]);
  });

  test('애플: 1개월·1년만. 2개월이나 주 단위는 뺀다', () => {
    const apple = (unit: 'day' | 'week' | 'month' | 'year', value: number): StoreProduct => ({ productId: 'pro', kind: 'subscription', price: '$1', apple: { subscriptionPeriod: { unit, value } } });
    expect(iapPlansOf(apple('month', 1)).map((p) => [p.period, p.planId, p.price, p.offerToken])).toEqual([['month', '', '$1', undefined]]);
    expect(iapPlansOf(apple('year', 1))[0]?.period).toBe('year');
    expect(iapPlansOf(apple('month', 2))).toEqual([]);
    expect(iapPlansOf(apple('week', 1))).toEqual([]);
    expect(iapPlansOf({ productId: 'pro', kind: 'subscription', price: '$1' })).toEqual([]);
  });

  test('구독이 아닌 상품은 요금제가 없다. 이름·주기 문구는 키트 문구를 쓴다', () => {
    expect(iapPlansOf({ productId: 'coins', kind: 'product', price: '$1' })).toEqual([]);
    const { kit } = createIap({ enabled: true, api: async () => null, storage: memoryStorage(), store: () => { throw new Error(); } });
    const [m, y] = iapPlansOf(google([offer('m', 'P1M'), offer('y', 'P1Y')])) as [ReturnType<typeof iapPlansOf>[0], ReturnType<typeof iapPlansOf>[0]];
    expect([iapPeriodLabel(kit, m), iapPlanName(kit, m), iapPeriodLabel(kit, y), iapPlanName(kit, y)]).toEqual(['매월', '월간', '매년', '연간']);
  });
});
