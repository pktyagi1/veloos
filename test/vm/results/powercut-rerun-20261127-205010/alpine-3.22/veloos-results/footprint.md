# VeloOS footprint report

- Host: Alpine Linux v3.22, kernel 6.12.81-0-virt, x86_64, 2 CPUs, 1978.8 MiB RAM
- containerd v2.2.1; image `docker.io/library/busybox:1.37`; network `none`
- Each row: settle 10s, then velod CPU averaged over 20s; memory in MiB
- Test counts are additional to existing workloads; daemon and shim memory includes those workloads
- Host used memory before this script's login: 297.1 MiB (MemTotal - MemAvailable)
- velod RSS/PSS before this script's login: 32.2 / 32.2 MiB
- velod RSS/PSS immediately after login: 26.7 / 26.7 MiB
- velod peak RSS before/after image pull: 97.6 / 97.6 MiB
- Peak RSS is the lifetime high-water mark, including password hashing, not current idle memory

| Test containers added | velod RSS | velod PSS | velod peak RSS | velod CPU % | containerd PSS | VeloOS shims | Shims PSS total | PSS per shim |
|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| 0 | 33.4 | 33.3 | 97.6 | 0.10 | 56.8 | 1 | 11.3 | 11.3 |
| 10 | 34.0 | 34.0 | 97.6 | 0.50 | 51.8 | 11 | 60.0 | 5.5 |

| Disk | MiB |
|---|---:|
| velod binary | 18.4 |
| veloctl binary | 14.5 |
| Data directory (/var/lib/veloos) | 0.0 |

PSS divides shared pages between processes, so it is the fair per-process
number. containerd starts one shim per running container; shims are
reported separately from velod.
