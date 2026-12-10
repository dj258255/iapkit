import { defineConfig } from 'vitest/config';

// example/(React Native 예제 앱)의 파일은 시험 대상이 아니다
export default defineConfig({ test: { include: ['test/**/*.test.ts'] } });
