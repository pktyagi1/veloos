# VeloOS footprint report

- Host: Alpine Linux v3.22, kernel 6.12.81-0-virt, x86_64, 2 CPUs, 1978.8 MiB RAM
- containerd v2.1.0; image `docker.io/library/busybox:1.37`; network `none`
- Each row: settle 10s, then velod CPU averaged over 20s; memory in MiB
- Test counts are additional to existing workloads; daemon and shim memory includes those workloads
- Host used memory before this script's login: 277.2 MiB (MemTotal - MemAvailable)
- velod RSS/PSS before this script's login: 31.8 / 31.8 MiB
- velod RSS/PSS immediately after login: 30.4 / 30.4 MiB
- velod peak RSS before/after image pull: 97.5 / 97.5 MiB
- Peak RSS is the lifetime high-water mark, including password hashing, not current idle memory

| Test containers added | velod RSS | velod PSS | velod peak RSS | velod CPU % | containerd PSS | VeloOS shims | Shims PSS total | PSS per shim |
|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| 0 | 33.7 | 33.7 | 97.5 | 0.20 | 52.5 | 1 | 12.1 | 12.1 |
| 10 | 36.0 | 36.0 | 97.5 | 0.55 | 51.3 | 11 | 64.4 | 5.9 |

| Disk | MiB |
|---|---:|
| velod binary | 18.4 |
| veloctl binary | 14.5 |
| Data directory (/var/lib/veloos) | 0.0 |

PSS divides shared pages between processes, so it is the fair per-process
number. containerd starts one shim per running container; shims are
reported separately from velod.
