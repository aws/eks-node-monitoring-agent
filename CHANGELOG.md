# Changelog

All notable changes to the EKS Node Monitoring Agent will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [v1.7.8] - 2026-12-04

### What's Changed

#### Features
- Add a trigger and worker for automatic log capture ([adbdd62](https://github.com/aws/eks-node-monitoring-agent/commit/adbdd625a59f5b1ab6acf0eeab05456b5e9a6a4d))
- Find the bucket for automatic log capture ([6b56404](https://github.com/aws/eks-node-monitoring-agent/commit/6b56404daf9d9d85e700be1879b9a5a6a4bc511b))
- Add the AutoLogCapture field to NodeDiagnostic ([0bec9f6](https://github.com/aws/eks-node-monitoring-agent/commit/0bec9f6b2e8d5d2fa3903ab99bc75c757e687760))
- Warn on nearly full partitions ([88e2ee2](https://github.com/aws/eks-node-monitoring-agent/commit/88e2ee24fc62b098d25ebe99a348a00437fe9c64))
- Add PSI and a /proc/vmstat delta to the console diagnostics ([dcf95c9](https://github.com/aws/eks-node-monitoring-agent/commit/dcf95c99dc56d47af1dff98a29739a4523450e1c))
- Add an NVML backend to the nvidia monitor ([4e6c53b](https://github.com/aws/eks-node-monitoring-agent/commit/4e6c53b8f6dcb4c25f1b5df09cf62f80affafc8b))
- Collect all IPAMD datastore files ([411a1a9](https://github.com/aws/eks-node-monitoring-agent/commit/411a1a99026181469109acf8a4c3d4a65aaaff2c))
- Support nodes running isolated pods (nitro-sandbox) ([3598948](https://github.com/aws/eks-node-monitoring-agent/commit/3598948552f41f84c185114a4ca3f378ddbe1998))
- Update the NVIDIA GPU instance type list ([d8c48d6](https://github.com/aws/eks-node-monitoring-agent/commit/d8c48d64f33a81254109147cb1440f5edb1b3550))

#### Bug Fixes
- Fix Auto Mode interfaceNotUp for lo/eni/eth interfaces ([809e71c](https://github.com/aws/eks-node-monitoring-agent/commit/809e71cc7231c729c816051d078a8d480ee9685e))
- Retry the NodeDiagnostic GetInformer instead of crashing on startup ([c34fc2d](https://github.com/aws/eks-node-monitoring-agent/commit/c34fc2d9ffd47c9482f03bf3d907e0c4d902c0bf))
- Re-check missing IP rules and routes before reporting ([eff2ea8](https://github.com/aws/eks-node-monitoring-agent/commit/eff2ea84e47beff0e9607f7735cf93d65cd775b5))
- Parse the nitro-sandbox shim config as TOML ([696e3ab](https://github.com/aws/eks-node-monitoring-agent/commit/696e3ab5aff60e0c2de614afae1e63f5f3c053c8))
- Add a 10s console write deadline so a stalled console cannot block diagnostics ([aa948f0](https://github.com/aws/eks-node-monitoring-agent/commit/aa948f0a840207afa394e48ed8b30e2576ec60b9))

#### Dependencies
- Bump Go to 1.27.4 ([c028159](https://github.com/aws/eks-node-monitoring-agent/commit/c0281592e09dae29193d9ab2ba0e1ce9871dbe34))
- Bump go.opentelemetry.io/otel/trace from 1.46.0 to 1.47.0 ([4c6d536](https://github.com/aws/eks-node-monitoring-agent/commit/4c6d536cfa02e2a968ecb6a87b085f8b56be49bc))

#### CI & Build
- Add the NvidiaHealthyVerdict e2e test ([502f452](https://github.com/aws/eks-node-monitoring-agent/commit/502f45293735f88abbbf1d917b81e94dbe752412))
- Add a --test-image flag for e2e fault-injection helper pods ([fb35806](https://github.com/aws/eks-node-monitoring-agent/commit/fb358066451f9f525c814c47d23e66d4c2b0f3ad))
- Read the pidfd inode in nitro-sandbox tests instead of assuming one ([b2835ef](https://github.com/aws/eks-node-monitoring-agent/commit/b2835efcd6e60d3b110c2691a546fe4ca79f2a2f))
- Bump the CI timeout to 60m ([419c351](https://github.com/aws/eks-node-monitoring-agent/commit/419c351a2f9cebee7b7ca87948e4630f23d30b45))

## [v1.7.7] - 2026-11-06

### What's Changed

#### Features
- Add EFADriverNotLoaded and EFARailCountMismatch networking checks ([122aca2](https://github.com/aws/eks-node-monitoring-agent/commit/122aca252b983f4179dadde42eb2b8859e0eba07))
- Add a systemd unit restarts metric ([5e235b2](https://github.com/aws/eks-node-monitoring-agent/commit/5e235b2d4aba481e53b3128b286a079da5aa3b62))
- Scrape eks-healthchecker metrics in nodediagnostic ([6a0492c](https://github.com/aws/eks-node-monitoring-agent/commit/6a0492cd7295c2dc4bf0457e75d4fe84399c679c))
- Remove the CoreDNS Auto Mode log collector in favor of logdog ([7db7bf3](https://github.com/aws/eks-node-monitoring-agent/commit/7db7bf3e4617db9b543a83729065114fac269d97))

#### Bug Fixes
- Report throttled cgroups accurately in CPU throttling collection ([bd628d7](https://github.com/aws/eks-node-monitoring-agent/commit/bd628d7d66204b8d6e30af73e8426cee633b4dae))
- Use the Auto Mode rest config host for the console apiserver check ([63d0e74](https://github.com/aws/eks-node-monitoring-agent/commit/63d0e7489334d5a7c5cac835c71d880134b7646f))
- Treat a directory path as absent in the file observer ([e179bb2](https://github.com/aws/eks-node-monitoring-agent/commit/e179bb28910cd2b7bc1448cf2b18218bdcbbec08))
- Set the node name as the event involvedObject UID so `kubectl describe node` shows NMA events ([911f898](https://github.com/aws/eks-node-monitoring-agent/commit/911f898a7702d4693d241175e391f45c42378162))
- Stop expanding explicitly empty CommonLogs lists to defaults ([e06a253](https://github.com/aws/eks-node-monitoring-agent/commit/e06a25393c9038c289aa4f2dfc252ebf7e0905f9))

#### Dependencies
- Bump golang.org/x/net to v0.62.0 ([521e766](https://github.com/aws/eks-node-monitoring-agent/commit/521e7661b42c8aeca6edcdef098008f82920571c))

## [v1.7.6] - 2026-10-27

This release rebuilds the agent against the latest distro minimal base image. There are no code changes since v1.7.5.

## [v1.7.5] - 2026-10-24

This release rebuilds the agent against the latest distro minimal image, and picks up the changes below.

### What's Changed

#### Features
- Add the NVML health checks ([f4c3b01](https://github.com/aws/eks-node-monitoring-agent/commit/f4c3b01a5373ed95bd13ae5b139f018e559dd516))
- Report a Fabric Manager that never starts ([8e79b5e](https://github.com/aws/eks-node-monitoring-agent/commit/8e79b5e2f67eb256530bf00884b8ffff3123d96a))

## [v1.7.4] - 2026-10-23

### What's Changed

#### Features
- Migrate Auto Mode IPAMD liveness to probe framework ([8b3efa2](https://github.com/aws/eks-node-monitoring-agent/commit/8b3efa20e0eae8ba4443340b693d3b8a5dc647b7))
- Add missing pod log patterns for parity with eks-log-collector.sh ([fbcf66b](https://github.com/aws/eks-node-monitoring-agent/commit/fbcf66b85466aeb58aeb6f1a05bf78f0c863db61))
- Add the NVML reader core ([e417439](https://github.com/aws/eks-node-monitoring-agent/commit/e417439ee7fa28779c02ca2d32fabe80eb0edc8a))
- Add NVML policy checks and XID events ([5cf67a3](https://github.com/aws/eks-node-monitoring-agent/commit/5cf67a377b92269e97499240140abc9794a4555a))
- Add NVML fabric and device checks, escalate a hung driver ([37eaf6f](https://github.com/aws/eks-node-monitoring-agent/commit/37eaf6fa091f9cafdfbb1b3b93c331a0180b1d75))

#### Bug Fixes
- Keep the sysctl dump when a single key cannot be read ([1e8fea2](https://github.com/aws/eks-node-monitoring-agent/commit/1e8fea280c01895fb1ff1063fcb84d876f0ff80d))
- Move the eks-networking-config-agent readyz probe to port 62350 ([e4eedac](https://github.com/aws/eks-node-monitoring-agent/commit/e4eedacebc949025f051c0e349b3bd65ccd04d45), [df857d3](https://github.com/aws/eks-node-monitoring-agent/commit/df857d31dd37b7295a8e87973eb46af591a17c58))
- Treat blank and version-mismatch fabric status as non-fatal, and rate-limit the resulting Warnings ([aa31b4e](https://github.com/aws/eks-node-monitoring-agent/commit/aa31b4ef7011d8da47373abe57dbca1c6fbad566))
- Correct the link saturation check ([557c560](https://github.com/aws/eks-node-monitoring-agent/commit/557c560d4d8536f4d9d1176d938fd0da1a2e97f6))
- Skip the Corefile readyz probe when the agent isn't installed ([380e4bb](https://github.com/aws/eks-node-monitoring-agent/commit/380e4bbd5a1fbecf9171d134dfde102d88cc4f97))
- Drop the goroutineleakprofile GOEXPERIMENT for Go 1.27 ([3ffe453](https://github.com/aws/eks-node-monitoring-agent/commit/3ffe45352804dc9a5dc8b475344902117c36d9e1))
- Restore the missing systemd monitor ([f8e0470](https://github.com/aws/eks-node-monitoring-agent/commit/f8e04707eef4a9d9d1b8a7ba4e02f41d5b1308d7))

#### Dependencies
- Bump golang.org/x/net to v0.60.0 ([62f9430](https://github.com/aws/eks-node-monitoring-agent/commit/62f9430a460ed3d5547d4b5bdfe9130237e6bfd4))
- Bump Go to 1.27.2 and AWS SDK libs ([0210be3](https://github.com/aws/eks-node-monitoring-agent/commit/0210be31994eb9b32dce9ac1af15918c79781313))
- Bump Go to 1.27.3 ([c4ff5f8](https://github.com/aws/eks-node-monitoring-agent/commit/c4ff5f86c11dc01ee978f49f17521d82896a2f57))

#### CI & Build
- Cut shared GitHub Actions runner usage ([a8089db](https://github.com/aws/eks-node-monitoring-agent/commit/a8089db85ba04d7ebc58a00c683f1deecdfa987e))
- Make hack/helm-docs.sh not leave an -e file behind on mac ([eb2c568](https://github.com/aws/eks-node-monitoring-agent/commit/eb2c56801de0425c5f385dbe741d47c37da7a0c4))
- Move GPU classification into a DCGM-free package ([640a418](https://github.com/aws/eks-node-monitoring-agent/commit/640a41842cd22e77e44fd00dd1831ebbb5013904))

## [v1.7.3] - 2026-10-05

### What's Changed

#### Features
- Add the probe runner and its failure semantics ([3cd9607](https://github.com/aws/eks-node-monitoring-agent/commit/3cd9607ace2ae5214ced90d632ba2c1cf04ad62d))
- Add http-loopback and systemd-dbus transports ([42dedf0](https://github.com/aws/eks-node-monitoring-agent/commit/42dedf083689b849fd9d01bd000a2921893c285c))
- Add an eks-networking-config-agent readyz monitor ([c1cd067](https://github.com/aws/eks-node-monitoring-agent/commit/c1cd067dd68f654045b4c2da0d406b0c53c0347a))
- Make the ipamd introspection address configurable via env var ([35abf7d](https://github.com/aws/eks-node-monitoring-agent/commit/35abf7ddf7e6e6c329e2606b21b0a9eae44edf1a))
- Add probe spec types and startup validation ([ddf9804](https://github.com/aws/eks-node-monitoring-agent/commit/ddf98048150e9ae1587f3b365f650f7ebc598a73))
- Support condition recovery in the node exporter ([405d7cc](https://github.com/aws/eks-node-monitoring-agent/commit/405d7cc54e32dfaaf1d759aabc1aa0553b94bc4a))
- Collect pstore files in the log-collector bundle ([53b8307](https://github.com/aws/eks-node-monitoring-agent/commit/53b830716afe03fab8789dcb10aca2808a17ecaa))
- Configure the DCGM power policy threshold ([d9a2874](https://github.com/aws/eks-node-monitoring-agent/commit/d9a287426cc832a163b31babadfb0b972fe0671f))

#### Bug Fixes
- Resolve the EKS endpoint per region for pre-prod stages in e2e ([8d4ad96](https://github.com/aws/eks-node-monitoring-agent/commit/8d4ad9620c3276787442e695839ae2de776f1dd5))
- Detect the GPU Operator device path for device count ([4953677](https://github.com/aws/eks-node-monitoring-agent/commit/49536778b56ce6bdcc737a280fee21ea18615d89))
- Clean up the fault-injection node in the neuron test ([907b88b](https://github.com/aws/eks-node-monitoring-agent/commit/907b88bb8f7dfc4048f2dfab1cf46b24cd96a312))
- Tolerate the NVIDIA GPU taint on the dcgm-server DaemonSet ([c8581aa](https://github.com/aws/eks-node-monitoring-agent/commit/c8581aadc46d4b91767898e8b2f3da770ab3da01))

#### CI & Build
- Route fabric manager status and device count through Classify; pin field messages ([a6078ee](https://github.com/aws/eks-node-monitoring-agent/commit/a6078eec07c47722e56a40d8d048ea624de40250))
- Extract a pure Classify seam with spec-derived tests in dcgm ([0119f1a](https://github.com/aws/eks-node-monitoring-agent/commit/0119f1a92154b6c7796ee1ff93ed4560b66a76b6))
- Add a containerized target for running checks on Linux ([a561e75](https://github.com/aws/eks-node-monitoring-agent/commit/a561e75486b3c797fccabd2e4600ab035ab8a2fa))

## [v1.7.2] - 2026-09-18

### What's Changed

#### Features
- Validate monitor config against registered plugins ([4ad319d](https://github.com/aws/eks-node-monitoring-agent/commit/4ad319de33db70376e5177f5ca2f1718ebc3a183))
- Enable NVIDIA/DCGM monitoring on arm64 GPU nodes ([e0b98b2](https://github.com/aws/eks-node-monitoring-agent/commit/e0b98b22323638f439c7c8bfcd0222a738f45f69))

#### Bug Fixes
- Register ZramHighUsage in reasons.yaml ([807d06b](https://github.com/aws/eks-node-monitoring-agent/commit/807d06bd64dae6187afd2120371391e70979b3b3))
- Downgrade NVLink lifetime counter code 71 to Warning on pre-Blackwell GPUs ([f0a2b3b](https://github.com/aws/eks-node-monitoring-agent/commit/f0a2b3b44dfd73480e7089c615313efcb4bdc55e))
- Use typed ResourceNotFoundException for addon skip check in e2e ([44474bb](https://github.com/aws/eks-node-monitoring-agent/commit/44474bba6699f27fb2af9f413e8aab4e48a17e08))

#### Dependencies
- Bump google.golang.org/grpc from 1.82.1 to 1.83.2 ([504eb24](https://github.com/aws/eks-node-monitoring-agent/commit/504eb244e807b228bc300a28ba4f061774628384), [0215b40](https://github.com/aws/eks-node-monitoring-agent/commit/0215b40e76cd53db58f6f46364ada875d095cfc4))

## [v1.7.1] - 2026-09-01

### What's Changed

#### Features
- Add generated name lookup for reason metadata ([bce215d](https://github.com/aws/eks-node-monitoring-agent/commit/bce215df5582fa2640163177765f55e4e344dfa4))
- Support an external DCGM hostengine ([47c1895](https://github.com/aws/eks-node-monitoring-agent/commit/47c18959c6acc85bd93edb40eb1016ca8de4ddae))
- Collect network-policy eBPF maps in the log-collector bundle ([a10b096](https://github.com/aws/eks-node-monitoring-agent/commit/a10b09667e99cb3136dc60a3ee21b03a9f9ea20d))
- Expand the default interface exclusion list ([51af549](https://github.com/aws/eks-node-monitoring-agent/commit/51af5494fde6d2ed4629df2ed9f847ae800957fd))

#### Bug Fixes
- Rate-limit console writes to avoid serial-console stalls ([b2dbbf2](https://github.com/aws/eks-node-monitoring-agent/commit/b2dbbf24e4af05dc5a4744d339a59855260e0e6d))
- Do not report intentional int3 traps as AppCrash ([1612d2c](https://github.com/aws/eks-node-monitoring-agent/commit/1612d2cea3850bed4d2bb905dc3247e2f198d5d5))
- Report the real process name for AppCrash segfaults ([5b3b41d](https://github.com/aws/eks-node-monitoring-agent/commit/5b3b41d2bf6ce38580f9c8eee26b59448ff8fde4))
- Bound collector execution so a blocked collector cannot stop diagnostics ([5557630](https://github.com/aws/eks-node-monitoring-agent/commit/55576308335269e36d9264dfc3010a2749262808))
- Resolve kubeconfig client certificate paths against the host mount ([cd174b1](https://github.com/aws/eks-node-monitoring-agent/commit/cd174b11c1c4df93453b2b252a78f266f039c844))
- Close the apiserver response body and reuse one client ([fe2129f](https://github.com/aws/eks-node-monitoring-agent/commit/fe2129f769592fdeb3e7c4d6fec477b9dcfb56da))
- Read the CA cert from the kubectl config ([3549615](https://github.com/aws/eks-node-monitoring-agent/commit/354961597dd1064e5f19504d873d7ad73c8a914b))

#### Dependencies
- Bump go.opentelemetry.io/otel to v1.46.0 ([ef98565](https://github.com/aws/eks-node-monitoring-agent/commit/ef9856500eaf069bb3917f3533abcf3106275125))
- Update Go dependencies ([b55e576](https://github.com/aws/eks-node-monitoring-agent/commit/b55e576d866c151146d49f5f91802c4143553241), [b7dea82](https://github.com/aws/eks-node-monitoring-agent/commit/b7dea820663dbbfa099eda7cb9a46dafef220b8c))

#### CI & Build
- Handle both ARN-form and plain-cluster-name kubeconfigs in ExtractClusterName ([0174ae6](https://github.com/aws/eks-node-monitoring-agent/commit/0174ae672a55fde34af804e54684cbf4808898ac))
- Bump Go from 1.26.4 to 1.26.6 ([dc07fac](https://github.com/aws/eks-node-monitoring-agent/commit/dc07fac0729efd47608420c2249cf7cffd61ead7))
- Emit gofmt-canonical generated code ([89ea036](https://github.com/aws/eks-node-monitoring-agent/commit/89ea0363ac55a45871e9a3df574056d39fed2967))

## [v1.7.0] - 2026-08-04

### What's Changed

#### Features
- Run nv-hostengine from the agent image ([366b33c](https://github.com/aws/eks-node-monitoring-agent/commit/366b33c110489fab76386109419b430586c3ce0f))
- Add block device I/O error detection to the storage monitor ([81d2b59](https://github.com/aws/eks-node-monitoring-agent/commit/81d2b59af8e7f781907fd0c71b874d64b3843b2d))
- Add regex based interface filtering ([18ad5aa](https://github.com/aws/eks-node-monitoring-agent/commit/18ad5aae682f9bda9fdf1ac5974006a4691e608e))

#### Bug Fixes
- Serve health probes before blocking startup work ([34ab39d](https://github.com/aws/eks-node-monitoring-agent/commit/34ab39dc7ba4bc4a63257a06c068ca6b20bfa829))
- Expose nodeSelector and priorityClassName in the config schema ([5e46075](https://github.com/aws/eks-node-monitoring-agent/commit/5e46075af25574d29bd373b80d068e62df51916f))

#### Dependencies
- Update Go dependencies ([104b426](https://github.com/aws/eks-node-monitoring-agent/commit/104b426a8f81413da561e2323a509bc17eca62f4), [5a907d6](https://github.com/aws/eks-node-monitoring-agent/commit/5a907d6dbfb425c8b49710a95b71e2ae731067b2), [3781e60](https://github.com/aws/eks-node-monitoring-agent/commit/3781e601342c93fa1725e1ce49243b4bc39a1996))
- Bump google.golang.org/grpc from 1.79.3 to 1.82.1 ([b577bee](https://github.com/aws/eks-node-monitoring-agent/commit/b577bee0f2a8a46247b5b8ad6bf40679c11aabf8))

#### CI & Build
- Derive dcgm-exporter flavor from pinned tag in the bump workflow ([950440d](https://github.com/aws/eks-node-monitoring-agent/commit/950440d0c34f2519abc90e227457264106ccb49c))

## [v1.6.7] - 2026-07-14

### What's Changed

#### Features
- Add Network Policy Agent (NPA) health monitoring for Auto Mode nodes ([0feeb19](https://github.com/aws/eks-node-monitoring-agent/commit/0feeb194f953ff0516d37d8a6da980debb44be91))
- Update NVIDIA GPU instance type list ([ba08cf0](https://github.com/aws/eks-node-monitoring-agent/commit/ba08cf0e0ee7d3af05c02e9b072e9c91d4de1190))

#### Bug Fixes
- Decode fabric health mask sub-fields to avoid false positives ([7fa23d5](https://github.com/aws/eks-node-monitoring-agent/commit/7fa23d5378a0c4e7d01f9df348a13fb73c87d6c7))
- Fix auto mode diagnostics fd leaks ([f67b42e](https://github.com/aws/eks-node-monitoring-agent/commit/f67b42ed0244f9136badf7dac475624c419afa46))
- Avoid nil panic for kubeconfigs without an exec credential plugin ([6952d89](https://github.com/aws/eks-node-monitoring-agent/commit/6952d8984e64b528d80beb4b048a15c45b9823b6))
- Show log levels below debug as debug ([cf6e7cb](https://github.com/aws/eks-node-monitoring-agent/commit/cf6e7cb9554754f33e81d815bed26145eb447384))

#### Dependencies
- Update Go dependencies ([7a40d8b](https://github.com/aws/eks-node-monitoring-agent/commit/7a40d8b60b1ce0d5c8d23b8c3bd0edbb604dae1d), [7ada842](https://github.com/aws/eks-node-monitoring-agent/commit/7ada842325f64e3e20ee0d1e6b4e5eb2ba88dbfd), [810e164](https://github.com/aws/eks-node-monitoring-agent/commit/810e164772a824ea8b9975a264d6f55285f0b7bb), [355a1d0](https://github.com/aws/eks-node-monitoring-agent/commit/355a1d063ceae5630d55579af4f318a83c021b80))

#### CI & Build
- Bump Go from 1.26.3 to 1.26.4 ([3e54867](https://github.com/aws/eks-node-monitoring-agent/commit/3e548670c45a5cc2e6798977280427ed147f96cb))
- Correct misleading non-root runtime comment in Dockerfile ([0b5a702](https://github.com/aws/eks-node-monitoring-agent/commit/0b5a702a18d82d928b35ac3d11ef847c31ddcae6))

## [v1.6.6] - 2026-06-10

### What's Changed

#### Features
- Add ClockUnsynchronized clock-sync detection in the kernel monitor ([716dc96](https://github.com/aws/eks-node-monitoring-agent/commit/716dc9656bfc4a9b1d14a6a1363aea740e1c8694))
- Add agent version info during build time ([aad3c15](https://github.com/aws/eks-node-monitoring-agent/commit/aad3c15bf7c3f0afdc76227fa415471dab2974ee))
- Capture Linux PSI metrics in the diagnostic bundle ([ecf655e](https://github.com/aws/eks-node-monitoring-agent/commit/ecf655e19d2b93ff50a41610ac9cd1080d5a71ce))
- Add extraObjects support to the Helm chart ([7544cd4](https://github.com/aws/eks-node-monitoring-agent/commit/7544cd4f3b163a27221f208f052cf79558ed9501))
- Add expected NVIDIA GPU count validation to the DeviceCount check ([b57fc91](https://github.com/aws/eks-node-monitoring-agent/commit/b57fc91113fcb27873972fc1af407e0e2af0d5f2))

#### Bug Fixes
- Emit FabricManagerNotRunning Fatal when fabric manager has failed ([09abb63](https://github.com/aws/eks-node-monitoring-agent/commit/09abb636083f5ecb80c332daaf17c85ff5d8d32d))
- Migrate networking CRI client to k8s.io upstream ([b022d1a](https://github.com/aws/eks-node-monitoring-agent/commit/b022d1a041a2dafb040a57fa7ac0841f5d7ec779))

#### Dependencies
- Update Go dependencies ([6a989b4](https://github.com/aws/eks-node-monitoring-agent/commit/6a989b4030c62da63eb457b5946b24d00c237b3e), [ce43f4f](https://github.com/aws/eks-node-monitoring-agent/commit/ce43f4ff51a0de60709ff9e6fd748e1e751dcf17))

#### CI & Build
- Bump Go from 1.26.2 to 1.26.3 ([1a114fb](https://github.com/aws/eks-node-monitoring-agent/commit/1a114fbacbd1fc6589434ef6c3b534003bbdafa8))
- Fix NVIDIA device count mismatch unit test ([37a9132](https://github.com/aws/eks-node-monitoring-agent/commit/37a9132456ad9725f3d06dc5122a962cecfaa28a))

## [v1.6.5] - 2026-05-14

### What's Changed

#### Features
- Add fabric manager detection for NVIDIA GPUs ([d6a3279](https://github.com/aws/eks-node-monitoring-agent/commit/d6a3279d8ad860cdc7856b68f972f97a6e1456ae))
- Add well-known XID codes from ECS agent and document resolution buckets ([47ac6d4](https://github.com/aws/eks-node-monitoring-agent/commit/47ac6d49148fb198cc6eb92adf05ba251b0abe19))

#### Bug Fixes
- Allowlist kube-proxy IPVS-mode reject chains ([b266023](https://github.com/aws/eks-node-monitoring-agent/commit/b2660236fcb79c064ec4a720e5708092696a82a1))
- Fix race condition in NodeDiagnostic CRD controller ([84e2371](https://github.com/aws/eks-node-monitoring-agent/commit/84e23718105f8062862547d788f610d2dda2362d))

#### Dependencies
- Bump `github.com/moby/spdystream` from 0.5.0 to 0.5.1 ([81d2a72](https://github.com/aws/eks-node-monitoring-agent/commit/81d2a72bf0e85cb09f039cc1494bc3a637b139e5))

#### CI & Build
- Bump Dockerfile Go version to 1.26.2 to fix CI ([fc51d2e](https://github.com/aws/eks-node-monitoring-agent/commit/fc51d2ebd4056a3ece080fe5d407394fe7162faf))
- Scope down bot permissions and disable caching in GitHub Actions ([42ee911](https://github.com/aws/eks-node-monitoring-agent/commit/42ee91140ad5b94dc90017229187d654d71466be))
- Refine NVIDIA e2e test execution ([ce19306](https://github.com/aws/eks-node-monitoring-agent/commit/ce19306df2a708a147719b811dbd230836f0a54c))
- Bump wait time for instance termination in e2e tests ([682a60f](https://github.com/aws/eks-node-monitoring-agent/commit/682a60f11608a566bb600f5aff334e022be694a4))
- Add CODEOWNERS file ([f9a071c](https://github.com/aws/eks-node-monitoring-agent/commit/f9a071c189383fd46dd292bcc43b430401a2c513))

## [v1.6.4] - 2026-04-10

### What's Changed

#### Features
- Allow users to allowlist custom iptables rules ([601a439](https://github.com/aws/eks-node-monitoring-agent/commit/601a4390664aa526d736d6d67aa4efde9662b996))
- Update well known XID codes ([4e89770](https://github.com/aws/eks-node-monitoring-agent/commit/4e89770c5cb345e16e7a2515c808bd2617d721bb))

#### Bug Fixes
- Bubble up S3 Upload errors to ND failure message ([1eeb36f](https://github.com/aws/eks-node-monitoring-agent/commit/1eeb36ffd35b26cf6add81730b871b59a83e8da9))
- Enforce VPC CNI pod name as a prefix ([165bf5e](https://github.com/aws/eks-node-monitoring-agent/commit/165bf5e83b70be59e9c9e1042496d1b471123b09))
- Ensure VPC CNI pod by init container ([993719d](https://github.com/aws/eks-node-monitoring-agent/commit/993719df643837ce650d0e47ea24d4ee5b341a95))

#### Dependencies
- Bump up the go version to 1.26.2 ([d0cb78a](https://github.com/aws/eks-node-monitoring-agent/commit/d0cb78a2115155d1fe52fe1cd6408d5e4bd48fe8))
- Update Go dependencies ([4cd1272](https://github.com/aws/eks-node-monitoring-agent/commit/4cd127250695f31a47fa09fd2d392ec003e914c9))

#### CI & Build
- Add CI to auto-update GPU list ([e85832c](https://github.com/aws/eks-node-monitoring-agent/commit/e85832c0e3796e7d7549e8d41c725a7b291b67f9))
- Add minimal permissions block to restrict GITHUB_TOKEN to read-only access ([e70f80e](https://github.com/aws/eks-node-monitoring-agent/commit/e70f80e5436c4f4c5069444f14b6cc5726bea4b2))
- CI runs only in parent repo ([11bacd6](https://github.com/aws/eks-node-monitoring-agent/commit/11bacd64a0b958dba289e2ad33dc409ba1104b7a))

## [v1.6.3] - 2026-04-03

### What's Changed

#### Features
- Add tcpdump packet capture support ([aea0cec](https://github.com/aws/eks-node-monitoring-agent/commit/aea0cec))
- Reduce noisy logs on clusters with alternative CNIs ([a3d468b](https://github.com/aws/eks-node-monitoring-agent/commit/a3d468b))
- Upgrade containerd from 1.7.8 to 2.2.1 ([d04fc2c](https://github.com/aws/eks-node-monitoring-agent/commit/d04fc2c))
- Make probe and affinities configurable ([c54c7c8](https://github.com/aws/eks-node-monitoring-agent/commit/c54c7c8))

#### Bug Fixes
- Tolerate IPAMD pod teardown ([45f85de](https://github.com/aws/eks-node-monitoring-agent/commit/45f85de))
- Short circuit in IPAMD proc lookup ([48e563c](https://github.com/aws/eks-node-monitoring-agent/commit/48e563c))
- Tolerate IPAMD startup up to ipamd monitor interval ([93c547f](https://github.com/aws/eks-node-monitoring-agent/commit/93c547f))
- Fix inconsistency between probe ports args in helm charts and addon configuration ([26869aa](https://github.com/aws/eks-node-monitoring-agent/commit/26869aa))

#### Dependencies
- Bump Go version to 1.26 ([78411a1](https://github.com/aws/eks-node-monitoring-agent/commit/78411a1))
- Update Go dependencies ([dfee87e](https://github.com/aws/eks-node-monitoring-agent/commit/dfee87e))

#### CI & Build
- Add CI to update Go deps ([9a4d17e](https://github.com/aws/eks-node-monitoring-agent/commit/9a4d17e))
- Automatically bump dcgm-exporter image version ([bed7e05](https://github.com/aws/eks-node-monitoring-agent/commit/bed7e05))
- Add kubetest2 sweeper to handle clean up of stale leaked resources ([025c96c](https://github.com/aws/eks-node-monitoring-agent/commit/025c96c))
- Optimize CI actions for e2e testing ([cdb2482](https://github.com/aws/eks-node-monitoring-agent/commit/cdb2482))
- Run unit test on PR creation ([cbbf06e](https://github.com/aws/eks-node-monitoring-agent/commit/cbbf06e))

## [v1.6.2] - 2026-03-23

### What's Changed

#### Features
- Add `kubectl ekslogs` plugin for NodeDiagnostic log collection ([a2a9660](https://github.com/aws/eks-node-monitoring-agent/commit/a2a9660))
- Add ZRAM usage monitoring to kernel monitor ([b7d3ed3](https://github.com/aws/eks-node-monitoring-agent/commit/b7d3ed3))
- Change `NvidiaDeviceCountMismatch` severity from Warning to Fatal ([8379e15](https://github.com/aws/eks-node-monitoring-agent/commit/8379e15))
- Add g7e instances to NVIDIA DCGM affinity list ([c46738a](https://github.com/aws/eks-node-monitoring-agent/commit/c46738a))

#### Bug Fixes
- Add `-o short-iso-precise` to all journalctl invocations for consistent ISO 8601 timestamps with timezone offset ([442308a](https://github.com/aws/eks-node-monitoring-agent/commit/442308a))

#### Dependencies
- Bump `google.golang.org/grpc` from 1.79.2 to 1.79.3 ([1fe8681](https://github.com/aws/eks-node-monitoring-agent/commit/1fe8681))
- Update Go dependencies ([929dce6](https://github.com/aws/eks-node-monitoring-agent/commit/929dce6))

## [v1.6.1] - 2026-03-17

### What's Changed

#### Features
- Add `resizePolicy` to chart for in-place pod vertical scaling ([61eb3fb](https://github.com/aws/eks-node-monitoring-agent/commit/61eb3fb))
- Collect automode component logs in dedicated folder ([65aa2c7](https://github.com/aws/eks-node-monitoring-agent/commit/65aa2c7))

#### Bug Fixes
- Remove `helm.sh/chart` from DaemonSet selector labels to fix immutable selector upgrade failures from v1.5.x ([a7ab4ee](https://github.com/aws/eks-node-monitoring-agent/commit/a7ab4ee))
- Allowlist Calico iptables chains in UnexpectedRejectRule check to prevent false-positive warnings ([14d813e](https://github.com/aws/eks-node-monitoring-agent/commit/14d813e))

#### Documentation
- Add example for overriding ports in configuration ([ae33d75](https://github.com/aws/eks-node-monitoring-agent/commit/ae33d75))

## [v1.6.0] - 2026-03-09

### What's Changed

#### Features
- Add per-monitor configuration to selectively disable monitors ([019a715](https://github.com/aws/eks-node-monitoring-agent/commit/019a715))
- Add "node" destination for NodeDiagnostic log collection ([e4d85ac](https://github.com/aws/eks-node-monitoring-agent/commit/e4d85ac))
- Add `global.podLabels` to Helm chart ([8479714](https://github.com/aws/eks-node-monitoring-agent/commit/8479714))
- Update NodeDiagnostic CRD for node destination ([05a4038](https://github.com/aws/eks-node-monitoring-agent/commit/05a4038))

#### Bug Fixes
- Fix NodeDiagnosticController using wrong kubeclient ([611fa46](https://github.com/aws/eks-node-monitoring-agent/commit/611fa46))
- Stabilize node condition transition time for multiple errors ([3f28f13](https://github.com/aws/eks-node-monitoring-agent/commit/3f28f13))
- Ignore DCGM health code 122 (IMEX unhealthy) in soak tests ([ebfcaa5](https://github.com/aws/eks-node-monitoring-agent/commit/ebfcaa5))
- Fix e2e agent manifest to only replace agent image, preserving DCGM image ([c3fa12e](https://github.com/aws/eks-node-monitoring-agent/commit/c3fa12e))
- Make nvidia monitor e2e tests more resilient ([b2521ca](https://github.com/aws/eks-node-monitoring-agent/commit/b2521ca))
- Add `containerRegistry` override to chart for addon platform compatibility

#### CI & Build
- Merge e2e-ci into e2e test suite ([cbb92a8](https://github.com/aws/eks-node-monitoring-agent/commit/cbb92a8))
- Add Makefile support for GOBIN env var for CI/CD build systems ([4a6b5dd](https://github.com/aws/eks-node-monitoring-agent/commit/4a6b5dd))
- Include e2e test binary and charts in release target ([5cb1fbc](https://github.com/aws/eks-node-monitoring-agent/commit/5cb1fbc), [c0c9c30](https://github.com/aws/eks-node-monitoring-agent/commit/c0c9c30))
- Install helm via `go install` for build environments without helm ([fb25103](https://github.com/aws/eks-node-monitoring-agent/commit/fb25103))
- Pass instance-type override to kubetest2 in CI ([29d170f](https://github.com/aws/eks-node-monitoring-agent/commit/29d170f))
- Move accelerated hardware monitors to separate parallel e2e block ([eadfaa8](https://github.com/aws/eks-node-monitoring-agent/commit/eadfaa8))
- Reduce CI flakiness and optimize resources ([631078f](https://github.com/aws/eks-node-monitoring-agent/commit/631078f))

## [v1.5.2]

### What's Changed
- Update base DCGM image to 4.5.2-4.8.1-ubuntu22.04 to resolve CVEs ([1a2cda4](https://github.com/aws/eks-node-monitoring-agent/commit/1a2cda4))

[v1.7.8]: https://github.com/aws/eks-node-monitoring-agent/compare/v1.7.7...v1.7.8
[v1.7.7]: https://github.com/aws/eks-node-monitoring-agent/compare/v1.7.6...v1.7.7
[v1.7.6]: https://github.com/aws/eks-node-monitoring-agent/compare/v1.7.5...v1.7.6
[v1.7.5]: https://github.com/aws/eks-node-monitoring-agent/compare/v1.7.4...v1.7.5
[v1.7.4]: https://github.com/aws/eks-node-monitoring-agent/compare/v1.7.3...v1.7.4
[v1.7.3]: https://github.com/aws/eks-node-monitoring-agent/compare/v1.7.2...v1.7.3
[v1.7.2]: https://github.com/aws/eks-node-monitoring-agent/compare/v1.7.1...v1.7.2
[v1.7.1]: https://github.com/aws/eks-node-monitoring-agent/compare/v1.7.0...v1.7.1
[v1.7.0]: https://github.com/aws/eks-node-monitoring-agent/compare/v1.6.7...v1.7.0
[v1.6.7]: https://github.com/aws/eks-node-monitoring-agent/compare/v1.6.6...v1.6.7
[v1.6.6]: https://github.com/aws/eks-node-monitoring-agent/compare/v1.6.5...v1.6.6
[v1.6.5]: https://github.com/aws/eks-node-monitoring-agent/compare/v1.6.4...v1.6.5
[v1.6.4]: https://github.com/aws/eks-node-monitoring-agent/compare/v1.6.3...v1.6.4
[v1.6.3]: https://github.com/aws/eks-node-monitoring-agent/compare/v1.6.2...v1.6.3
[v1.6.2]: https://github.com/aws/eks-node-monitoring-agent/compare/v1.6.1...v1.6.2
[v1.6.1]: https://github.com/aws/eks-node-monitoring-agent/compare/v1.6.0...v1.6.1
[v1.6.0]: https://github.com/aws/eks-node-monitoring-agent/compare/v1.5.2...v1.6.0
[v1.5.2]: https://github.com/aws/eks-node-monitoring-agent/compare/v1.5.1...v1.5.2
