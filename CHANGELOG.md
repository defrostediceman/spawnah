# Changelog

The notes of later releases are on [GitHub's releases page](https://github.com/defrostediceman/spawnah/releases).

## [0.1.4](https://github.com/defrostediceman/spawnah/compare/v0.1.3...v0.1.4) (2026-12-11)


### Bug Fixes

* **api:** end a console when either end hangs up, though the other reads nothing ([3eba0a8](https://github.com/defrostediceman/spawnah/commit/3eba0a86d086478778cda76cea944a78975c61cc))
* **api:** hold up neither end of a console as it ends ([2685160](https://github.com/defrostediceman/spawnah/commit/26851603f90658dac6e7f5abf8cf2dafbf695040))
* **images:** make argument bounds explicit ([0753e13](https://github.com/defrostediceman/spawnah/commit/0753e1389cbab92229f15c0ff6bb606e3ecb344d))
* **status:** report installed resources without a spec ([f1cb497](https://github.com/defrostediceman/spawnah/commit/f1cb4977604a48e02cc419c4e56bfc183a5f407f))
* **vm:** shut a guest down cleanly where systemd-vmspawn has no control socket ([fbf8b9e](https://github.com/defrostediceman/spawnah/commit/fbf8b9e02e954de185226f64102698b0e7f7d1fe))

## [0.1.3](https://github.com/defrostediceman/spawnah/compare/v0.1.2...v0.1.3) (2026-12-10)


### Bug Fixes

* **deps:** go 1.27.5, for its standard library's security fixes ([6a806a2](https://github.com/defrostediceman/spawnah/commit/6a806a20f8055589f47c81feb2fbbcc2d2026409))
* **deps:** update x/net for security fixes ([e73020e](https://github.com/defrostediceman/spawnah/commit/e73020ee32133d38f16aece8d26281204c0b6ed9))

## [0.1.2](https://github.com/defrostediceman/spawnah/compare/v0.1.1...v0.1.2) (2026-12-10)


### Bug Fixes

* **release:** keep cosign's trust cache out of the release files ([73cd8d5](https://github.com/defrostediceman/spawnah/commit/73cd8d5941d2e34667dc82660640c62bcedb800b))

## [0.1.1](https://github.com/defrostediceman/spawnah/compare/v0.1.0...v0.1.1) (2026-12-10)


### Bug Fixes

* **release:** keep the release pr current, relabel in its own job & reopen the next ([48a97b4](https://github.com/defrostediceman/spawnah/commit/48a97b4f3a0e8423ba3c698c80a62dedbc426897))
* **release:** let the mark job read the repository ([e12a024](https://github.com/defrostediceman/spawnah/commit/e12a0249583f4f4006d06641e5de80888ec0e4dc))
* **release:** sign in a subshell & dry run outside the checkout ([5dbf526](https://github.com/defrostediceman/spawnah/commit/5dbf526f277c4c6d215e2e453c2b7e404606ed7a))
* **release:** sign rpms from the asset directory ([f3408d8](https://github.com/defrostediceman/spawnah/commit/f3408d8650e94ce9e7113d5cffafe773f2a34462))
