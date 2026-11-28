# VeloOS footprint report

- Host: Ubuntu 24.04.5 LTS, kernel 6.8.0-147-generic, x86_64, 2 CPUs, 1967.6 MiB RAM
- containerd v2.2.1; image `docker.io/library/busybox:1.37`; network `none`
- Each row: settle 10s, then velod CPU averaged over 20s; memory in MiB
- Test counts are additional to existing workloads; daemon and shim memory includes those workloads
- Host used memory before this script's login: 346.2 MiB (MemTotal - MemAvailable)
- velod RSS/PSS before this script's login: 32.0 / 32.0 MiB
- velod RSS/PSS immediately after login: 25.0 / 25.0 MiB
- velod peak RSS before/after image pull: 95.9 / 95.9 MiB
- Peak RSS is the lifetime high-water mark, including password hashing, not current idle memory

| Test containers added | velod RSS | velod PSS | velod peak RSS | velod CPU % | containerd PSS | VeloOS shims | Shims PSS total | PSS per shim |
|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| 0 | 26.5 | 26.5 | 95.9 | 0.30 | 51.2 | 1 | 10.5 | 10.5 |
| 10 | 28.5 | 28.5 | 95.9 | 0.90 | 50.8 | 11 | 43.3 | 3.9 |

| Disk | MiB |
|---|---:|
| velod binary | 18.4 |
| veloctl binary | 14.5 |
| Data directory (/var/lib/veloos) | 0.2 |

PSS divides shared pages between processes, so it is the fair per-process
number. containerd starts one shim per running container; shims are
reported separately from velod.
