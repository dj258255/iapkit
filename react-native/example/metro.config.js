const path = require('path');
const { getDefaultConfig, mergeConfig } = require('@react-native/metro-config');

// 패키지(iapkit-react-native)는 상위 폴더(react-native/)에 있고 node_modules에 링크로 들어온다.
// Metro가 상위 폴더를 감시하고, 패키지가 가져오는 react는 앱 쪽 하나만 쓰도록 맞춘다.
const pkgRoot = path.resolve(__dirname, '..');

/** @type {import('@react-native/metro-config').MetroConfig} */
const config = {
  watchFolders: [pkgRoot],
  resolver: {
    nodeModulesPaths: [path.resolve(__dirname, 'node_modules')],
    // 상위 폴더의 node_modules(시험용 react 등)가 번들에 섞이지 않게 막는다
    blockList: [
      new RegExp(`${path.resolve(pkgRoot, 'node_modules').replace(/[\\/]/g, '[\\\\/]')}[\\\\/].*`),
    ],
  },
};

module.exports = mergeConfig(getDefaultConfig(__dirname), config);
