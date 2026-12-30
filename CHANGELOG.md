# Changelog

## 0.1.0 (2026-12-30)


### ⚠ BREAKING CHANGES

* **runtime:** let a guest move live right after its boot
* **runtime:** take user_data, and ignore it in a repeated create
* make an AttachVolume safe to repeat, and give each disk its serial number
* a new console session takes over, and ends with the epoch of its VM

### Features

* a new console session takes over, and ends with the epoch of its VM ([24c9d50](https://github.com/ectobase/ectobase-provider-cloud-hypervisor/commit/24c9d505aab16ce2a5d6718838e9df5e334f6401))
* make an AttachVolume safe to repeat, and give each disk its serial number ([a8263e4](https://github.com/ectobase/ectobase-provider-cloud-hypervisor/commit/a8263e49b17eb4ea28e0980abd8b2396b20e26b3))
* move a guest live only to a host that gives it the same ([#9](https://github.com/ectobase/ectobase-provider-cloud-hypervisor/issues/9)) ([a4132a8](https://github.com/ectobase/ectobase-provider-cloud-hypervisor/commit/a4132a8df6269dac0a52de30b544efbdad219d04))
* **runtime:** let a guest move live right after its boot ([1def393](https://github.com/ectobase/ectobase-provider-cloud-hypervisor/commit/1def39304362a7b93286c47ded457fd6c3b2b9fd))
* **runtime:** make AttachInterface safe to repeat ([#7](https://github.com/ectobase/ectobase-provider-cloud-hypervisor/issues/7)) ([fb50bc3](https://github.com/ectobase/ectobase-provider-cloud-hypervisor/commit/fb50bc39b41fbf5137ed5a89a8b4b57d337dc9fa))
* **runtime:** report guest activation after a live add ([#12](https://github.com/ectobase/ectobase-provider-cloud-hypervisor/issues/12)) ([9ba69b0](https://github.com/ectobase/ectobase-provider-cloud-hypervisor/commit/9ba69b0dde8c013ed42778e98c94c6dd127908aa))
* **runtime:** seed ERI guest hostnames ([#14](https://github.com/ectobase/ectobase-provider-cloud-hypervisor/issues/14)) ([4b7805e](https://github.com/ectobase/ectobase-provider-cloud-hypervisor/commit/4b7805e0876056c074a4742505e659b63caa8c8c))
* **runtime:** take user_data, and ignore it in a repeated create ([da5e890](https://github.com/ectobase/ectobase-provider-cloud-hypervisor/commit/da5e8901386652c6f030adb7fef0670219a39177))


### Bug Fixes

* **nix:** patch Cloud Hypervisor, which could hang when a disk is unplugged ([6c7e78f](https://github.com/ectobase/ectobase-provider-cloud-hypervisor/commit/6c7e78f26ed3188e30c1b6951c6352e99a6b9f28))


### Dependencies

* move core to 57ae35e5f03e ([f653fe1](https://github.com/ectobase/ectobase-provider-cloud-hypervisor/commit/f653fe18d72f19f2626cdd4e6ca27cb04725fead))
* move core to b01020969d9e ([be4e7f4](https://github.com/ectobase/ectobase-provider-cloud-hypervisor/commit/be4e7f473030098d761d3bc67052a2294c21aa43))
* move to the core that plugs interfaces into running VMs ([#8](https://github.com/ectobase/ectobase-provider-cloud-hypervisor/issues/8)) ([71098be](https://github.com/ectobase/ectobase-provider-cloud-hypervisor/commit/71098be3ac245a31c7cc77bf0907af903640768d))
* move to the core that plugs network interfaces into running VMs ([71098be](https://github.com/ectobase/ectobase-provider-cloud-hypervisor/commit/71098be3ac245a31c7cc77bf0907af903640768d))
