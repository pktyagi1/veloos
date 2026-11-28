# VeloOS footprint report

- Host: Alpine Linux v3.22, kernel 6.12.81-0-virt, x86_64, 2 CPUs, 1978.8 MiB RAM
- containerd v2.2.1; image `docker.io/library/busybox:1.37`; network `none`
- Each row: settle 10s, then velod CPU averaged over 20s; memory in MiB
- Test counts are additional to existing workloads; daemon and shim memory includes those workloads
- velod RSS/PSS before this script's login: 25.9 / 25.9 MiB
- velod RSS/PSS immediately after login: 26.2 / 26.1 MiB
- velod peak RSS before/after image pull: 91.4 / 91.4 MiB
- Peak RSS is the lifetime high-water mark, including password hashing, not current idle memory

| Test containers added | velod RSS | velod PSS | velod peak RSS | velod CPU % | containerd PSS | VeloOS shims | Shims PSS total | PSS per shim |
|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| 0 | 27.5 | 27.5 | 91.4 | 0.15 | 57.8 | 1 | 12.4 | 12.4 |
| 10 | 29.9 | 29.9 | 91.4 | 0.40 | 58.1 | 11 | 65.8 | 6.0 |

| Disk | MiB |
|---|---:|
| velod binary | 18.3 |
| veloctl binary | 14.5 |
| Data directory (/var/lib/veloos) | 0.0 |

PSS divides shared pages between processes, so it is the fair per-process
number. containerd starts one shim per running container; shims are
reported separately from velod.
