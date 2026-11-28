# VeloOS footprint report

- Host: Alpine Linux v3.22, kernel 6.12.81-0-virt, x86_64, 2 CPUs, 1978.8 MiB RAM
- containerd v2.2.1; image `docker.io/library/busybox:1.37`; network `none`
- Each row: settle 10s, then velod CPU averaged over 20s; memory in MiB
- Test counts are additional to existing workloads; daemon and shim memory includes those workloads
- Host used memory before this script's login: 275.4 MiB (MemTotal - MemAvailable)
- velod RSS/PSS before this script's login: 32.1 / 32.1 MiB
- velod RSS/PSS immediately after login: 25.7 / 25.7 MiB
- velod peak RSS before/after image pull: 96.6 / 96.6 MiB
- Peak RSS is the lifetime high-water mark, including password hashing, not current idle memory

| Test containers added | velod RSS | velod PSS | velod peak RSS | velod CPU % | containerd PSS | VeloOS shims | Shims PSS total | PSS per shim |
|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| 0 | 32.2 | 32.2 | 96.6 | 0.15 | 54.6 | 1 | 12.6 | 12.6 |
| 10 | 33.3 | 33.3 | 96.6 | 0.35 | 53.0 | 11 | 58.6 | 5.3 |

| Disk | MiB |
|---|---:|
| velod binary | 18.4 |
| veloctl binary | 14.5 |
| Data directory (/var/lib/veloos) | 0.0 |

PSS divides shared pages between processes, so it is the fair per-process
number. containerd starts one shim per running container; shims are
reported separately from velod.
