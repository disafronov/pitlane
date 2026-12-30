# Changelog

## [1.7.4](https://github.com/TuroYT/pitlane/compare/v1.7.3...v1.7.4) (2026-12-30)


### Bug Fixes

* **pool:** let jobs start while cache volumes are measured ([c818b0a](https://github.com/TuroYT/pitlane/commit/c818b0aab9cf5ecb850ee4e6d888032f05431294))
* **pool:** let jobs start while cache volumes are measured ([3ec9b41](https://github.com/TuroYT/pitlane/commit/3ec9b41c90f8bfb57f54093d7fe4cfa5d0ba5caa))


### Documentation

* add Zipline to the hosted runners ([cb12c51](https://github.com/TuroYT/pitlane/commit/cb12c518a4963233b89f3c16dce6c13c3cfefcc9))
* add Zipline to the hosted runners ([27fa349](https://github.com/TuroYT/pitlane/commit/27fa3495b4f525f51e93aee438eb9042f04dd1ca))
* Zipline in a sentence of its own, billed by the millisecond ([378efb6](https://github.com/TuroYT/pitlane/commit/378efb6fdf36e00fd4e536636a46c2165190fec1))

## [1.7.3](https://github.com/TuroYT/pitlane/compare/v1.7.2...v1.7.3) (2026-12-25)


### Bug Fixes

* **pool:** remove the runner images of former releases when the disk is low ([168403d](https://github.com/TuroYT/pitlane/commit/168403dbe33ffcf2956a3cfd0475b3ff376eeb88))
* **pool:** remove the runner images of former releases when the disk is low ([712066a](https://github.com/TuroYT/pitlane/commit/712066a8ebef99f635109d1f4801cd846c0f4e9f))
* **runner:** update the GitHub runner to 2.339.1 ([ea60642](https://github.com/TuroYT/pitlane/commit/ea606428896c92f4e3d7ed77f94b8179e7a192be))
* **runner:** update the GitHub runner to 2.339.1 ([e9a8356](https://github.com/TuroYT/pitlane/commit/e9a83560c0f31b83016451fe4138852671fe9eca))

## [1.7.2](https://github.com/TuroYT/pitlane/compare/v1.7.1...v1.7.2) (2026-12-24)


### Bug Fixes

* **pool:** remove unreachable cache volumes before warm images ([66b83dd](https://github.com/TuroYT/pitlane/commit/66b83dd8dd7bb2f629225872f495cd5fa0fad7c0))
* **pool:** remove unreachable cache volumes before warm images ([03cd50e](https://github.com/TuroYT/pitlane/commit/03cd50e4ce8666aff351c89d62ed33be3e4072f6))

## [1.7.1](https://github.com/TuroYT/pitlane/compare/v1.7.0...v1.7.1) (2026-12-20)


### Bug Fixes

* **releases:** tell 401, 403 and 404 apart and quote what GitHub said ([#139](https://github.com/TuroYT/pitlane/issues/139)) ([7f94ab6](https://github.com/TuroYT/pitlane/commit/7f94ab63d69bba5648a8ec726de07fe574422bc4))

## [1.7.0](https://github.com/TuroYT/pitlane/compare/v1.6.0...v1.7.0) (2026-12-16)


### Features

* **dashboard:** stop running jobs to free memory ([4532e56](https://github.com/TuroYT/pitlane/commit/4532e56170a8cfee7e59adde2b07faf154c3410a))
* **pool:** optional RAM disk for slot Docker data and workspace ([#136](https://github.com/TuroYT/pitlane/issues/136)) ([8d727c0](https://github.com/TuroYT/pitlane/commit/8d727c01478b94c25fda82554d077332ba30424a))


### Bug Fixes

* **dashboard:** mark the stop requests as not awaited ([7738d56](https://github.com/TuroYT/pitlane/commit/7738d56fc055a1cb96d4f219f13e4e2e8069e45d))
* **deps:** update web dependencies (non-major) ([#132](https://github.com/TuroYT/pitlane/issues/132)) ([50dcba8](https://github.com/TuroYT/pitlane/commit/50dcba8f01c52337d631515d96eb910ec12e579a))
* **scaler:** close jobs whose end was never reported ([#133](https://github.com/TuroYT/pitlane/issues/133)) ([59c0e4b](https://github.com/TuroYT/pitlane/commit/59c0e4beeec6069ff6cf870ff78c1cb1bc330ee1))

## [1.6.0](https://github.com/TuroYT/pitlane/compare/v1.5.2...v1.6.0) (2026-12-10)


### Features

* **releases:** add a Releases tab (versions, changelog, release pull request) ([#122](https://github.com/TuroYT/pitlane/issues/122)) ([61d8c1d](https://github.com/TuroYT/pitlane/commit/61d8c1d3b3b504e7152a419f8a3ffa11245163d9))


### Bug Fixes

* **store:** make migrations safe for databases upgraded from v1.4 ([#124](https://github.com/TuroYT/pitlane/issues/124)) ([8cf1160](https://github.com/TuroYT/pitlane/commit/8cf11604c3a74b456524d58dbc1f8ff462f14f3d)), closes [#123](https://github.com/TuroYT/pitlane/issues/123)

## [1.5.2](https://github.com/TuroYT/pitlane/compare/v1.5.1...v1.5.2) (2026-12-08)


### Bug Fixes

* **runner:** install pnpm and yarn with npm instead of corepack ([#120](https://github.com/TuroYT/pitlane/issues/120)) ([abe878e](https://github.com/TuroYT/pitlane/commit/abe878efbf8a93bed2bc34ed0c9bf29ef1a30823))

## [1.5.1](https://github.com/TuroYT/pitlane/compare/v1.5.0...v1.5.1) (2026-12-08)


### Bug Fixes

* **docker:** install pnpm with npm instead of corepack ([20347cb](https://github.com/TuroYT/pitlane/commit/20347cbad0d819449a7f624ecc19093a4cb9f0ec))
* **scaler:** stop preparing slots for jobs canceled while queued ([#117](https://github.com/TuroYT/pitlane/issues/117)) ([81c9016](https://github.com/TuroYT/pitlane/commit/81c9016dbbf605527f2ba07928e2faa56b73d4ac))

## [1.5.0](https://github.com/TuroYT/pitlane/compare/v1.4.0...v1.5.0) (2026-12-07)


### Features

* **server:** let admins turn strict mode off on public targets ([0c04b01](https://github.com/TuroYT/pitlane/commit/0c04b016d54053dad211034cf63ae4c12f4aacbd))
* **server:** let admins turn strict mode off on public targets ([ef3d5c8](https://github.com/TuroYT/pitlane/commit/ef3d5c86f0f27d1ecfaa720198d79bf719cc6d0f))


### Bug Fixes

* **deps:** update go modules (non-major) ([18764da](https://github.com/TuroYT/pitlane/commit/18764da8d2de5cd59373532230846cced8e804db))
* **deps:** update go modules (non-major) ([250dc01](https://github.com/TuroYT/pitlane/commit/250dc016d556019580738753c4df195f9d2b4a16))
* **deps:** update web dependencies (non-major) ([fcf12a6](https://github.com/TuroYT/pitlane/commit/fcf12a654652720720ce588f1acbd71db18d4ebe))
* **deps:** update web dependencies (non-major) ([8e7dc55](https://github.com/TuroYT/pitlane/commit/8e7dc55de08f6a3a12a0401fb1ba9b42031afd70))
