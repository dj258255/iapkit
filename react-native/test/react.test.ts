import { createElement } from 'react';
import { renderToString } from 'react-dom/server';
import { describe, expect, test } from 'vitest';
import { IapProvider, useEntitlements, useIap } from '../src/react';
import { harness } from './helpers';

function Probe() {
  const e = useEntitlements();
  const i = useIap();
  return createElement('p', null, `${e.has('pro')}|${e.unitsFor('')}|${i.busy}|${i.plans.length}|${typeof i.buy}`);
}

describe('훅', () => {
  test('권한 사본과 결제 상태를 읽는다', () => {
    const h = harness();
    h.iap.entitlements.apply({ entitlements: ['pro'], unitsByTarget: { '': 4 } }, false);
    h.iap.service.busy = true;
    h.iap.service.reset(); // 스냅샷을 새로 만든다
    const html = renderToString(createElement(IapProvider, { iap: h.iap, autoStart: false }, createElement(Probe)));
    expect(html).toContain('true|4|false|0|function');
  });

  test('Provider 밖에서 쓰면 알려 준다', () => {
    expect(() => renderToString(createElement(Probe))).toThrow('IapProvider');
  });
});
