// 작은 도우미. 서버 JSON은 믿지 않고 모양을 확인하며 읽는다.

export type Json = Record<string, unknown>;

export const isRecord = (v: unknown): v is Json => typeof v === 'object' && v !== null && !Array.isArray(v);

/** Dart의 '${v ?? ''}'와 같다: null이나 없는 값은 빈 문자열 */
export const str = (v: unknown): string => (v === null || v === undefined ? '' : String(v));

/** 숫자면 정수로(소수점 아래 버림), 아니면 undefined */
export const int = (v: unknown): number | undefined => (typeof v === 'number' && Number.isFinite(v) ? Math.trunc(v) : undefined);

/** ISO 8601 날짜 문자열만 읽는다. 날짜가 아닌 말('1' 같은 것까지 날짜로 읽는 Date.parse의 느슨함)은 null */
export function parseDate(v: unknown): Date | null {
  if (typeof v !== 'string' || !/^\d{4}-\d{2}-\d{2}/.test(v)) return null;
  const t = Date.parse(v);
  return Number.isNaN(t) ? null : new Date(t);
}

export const sleep = (ms: number): Promise<void> => new Promise((r) => setTimeout(r, ms));

/** 변경을 알리는 작은 저장소. React의 useSyncExternalStore에 그대로 넘길 수 있다 */
export abstract class Observable<S> {
  private listeners = new Set<() => void>();
  private snap: S | undefined;

  protected abstract buildSnapshot(): S;

  subscribe = (listener: () => void): (() => void) => {
    this.listeners.add(listener);
    return () => {
      this.listeners.delete(listener);
    };
  };

  /** 알릴 때마다 새 객체. 알리지 않으면 같은 객체를 돌려준다(useSyncExternalStore 조건) */
  getSnapshot = (): S => (this.snap ??= this.buildSnapshot());

  protected notify(): void {
    this.snap = this.buildSnapshot();
    for (const l of [...this.listeners]) l();
  }
}
