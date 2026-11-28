# VeloOS footprint report

- Host: Alpine Linux v3.22, kernel 6.12.81-0-virt, x86_64, 2 CPUs, 1978.8 MiB RAM
- containerd v2.2.1; image `docker.io/library/busybox:1.37`; network `none`
- Each row: settle 10s, then velod CPU averaged over 20s; memory in MiB
- Test counts are additional to existing workloads; daemon and shim memory includes those workloads
- Host used memory before this script's login: 272.4 MiB (MemTotal - MemAvailable)
- velod RSS/PSS before this script's login: 32.9 / 32.9 MiB
- velod RSS/PSS immediately after login: 26.5 / 26.5 MiB
- velod peak RSS before/after image pull: 96.9 / 96.9 MiB
- Peak RSS is the lifetime high-water mark, including password hashing, not current idle memory

| Test containers added | velod RSS | velod PSS | velod peak RSS | velod CPU % | containerd PSS | VeloOS shims | Shims PSS total | PSS per shim |
|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| 0 | 29.5 | 29.5 | 96.9 | 0.10 | 54.7 | 1 | 12.2 | 12.2 |
| 10 | 32.8 | 32.8 | 96.9 | 0.60 | 53.8 | 11 | 58.4 | 5.3 |

| Disk | MiB |
|---|---:|
| velod binary | 18.4 |
| veloctl binary | 14.5 |
| Data directory (/var/lib/veloos) | 0.0 |

PSS divides shared pages between processes, so it is the fair per-process
number. containerd starts one shim per running container; shims are
reported separately from velod.
