// Flutter판 test/iap_kit_test.dart의 '결제 경로 훅' 묶음과 같은 항목.
import { describe, expect, test } from 'vitest';
import { EntitlementStore, IapKit, IapPayments, type IapPaymentContext } from '../src';
import { memoryStorage } from './helpers';

function setup(route: 'apple' | 'google' | null, country = 'deu') {
  const kit = new IapKit({ enabled: true, api: async () => null, storage: memoryStorage(), store: () => { throw new Error('스토어를 만들면 안 된다'); } });
  const ent = new EntitlementStore(kit);
  ent.apply({
    routes: ['apple', 'google'],
    web: [
      { route: 'stripe', productId: 'plus.year', currency: 'EUR', amount: 4999 },
      { route: 'toss', productId: 'plus.year', currency: 'KRW', amount: 49000 },
      { route: '', productId: 'bad', amount: 1 },
    ],
  }, false);
  const pay = new IapPayments(ent, { storefront: async () => (route ? { route, country: country.toUpperCase() } : null) });
  return { ent, pay };
}

describe('결제 경로 훅', () => {
  test('판단 함수가 없으면 늘 앱 안 결제', async () => {
    const { pay, ent } = setup('apple');
    expect(ent.webOffers.length).toBe(2);
    expect(await pay.choose('plus.year')).toEqual({ path: 'store' });
  });

  test('판단 함수에 플랫폼 · 나라 · 웹 금액을 넘기고, 고른 PG의 금액을 붙여 돌려준다', async () => {
    const { pay } = setup('apple');
    let seen: IapPaymentContext | null = null;
    pay.chooser = (c) => {
      seen = c;
      return c.storefront === 'DEU' ? { path: 'appleExternal', route: 'stripe' } : { path: 'store' };
    };
    const got = await pay.choose('plus.year');
    expect([seen!.platform, seen!.storefront, seen!.webOffers.length]).toEqual(['ios', 'DEU', 2]);
    expect([got.path, got.route, got.offer?.amount, got.offer?.currency]).toEqual(['appleExternal', 'stripe', 4999, 'EUR']);
  });

  test('고를 수 없는 답은 앱 안 결제로 돌린다', async () => {
    const { pay } = setup('google');
    pay.chooser = () => ({ path: 'appleExternal', route: 'stripe' });
    expect((await pay.choose('plus.year')).path).toBe('store');
    pay.chooser = () => ({ path: 'googleExternal', route: 'paypal' });
    expect((await pay.choose('plus.year')).path).toBe('store');
    pay.chooser = () => ({ path: 'web', route: 'toss' });
    expect((await pay.choose('other.item')).path).toBe('store');
    const ok = await pay.choose('plus.year');
    expect([ok.path, ok.offer?.amount]).toEqual(['web', 49000]);
  });

  test('스토어를 모르면 플랫폼 other · 나라 빈 값으로 묻는다. /iap/me에 web이 없으면 웹 금액을 비운다', async () => {
    const { pay, ent } = setup(null);
    let ctx: IapPaymentContext | null = null;
    pay.chooser = (c) => {
      ctx = c;
      return { path: 'store' };
    };
    await pay.choose('plus.year');
    expect([ctx!.platform, ctx!.storefront]).toEqual(['other', '']);
    ent.apply({ routes: ['apple'] }, false);
    expect(ent.webOffers).toEqual([]);
  });
});
