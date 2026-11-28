# VeloOS footprint report

- Host: Arch Linux, kernel 7.3.4-arch1-2, x86_64, 2 CPUs, 1958.2 MiB RAM
- containerd v2.2.1; image `docker.io/library/busybox:1.37`; network `none`
- Each row: settle 10s, then velod CPU averaged over 20s; memory in MiB
- Test counts are additional to existing workloads; daemon and shim memory includes those workloads
- velod RSS/PSS before this script's login: 29.8 / 29.8 MiB
- velod RSS/PSS immediately after login: 28.2 / 28.2 MiB
- velod peak RSS before/after image pull: 93.8 / 93.8 MiB
- Peak RSS is the lifetime high-water mark, including password hashing, not current idle memory

| Test containers added | velod RSS | velod PSS | velod peak RSS | velod CPU % | containerd PSS | VeloOS shims | Shims PSS total | PSS per shim |
|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| 0 | 31.9 | 31.9 | 93.8 | 0.25 | 59.9 | 1 | 12.7 | 12.7 |
| 10 | 34.1 | 34.1 | 93.8 | 1.00 | 60.2 | 11 | 67.2 | 6.1 |

| Disk | MiB |
|---|---:|
| velod binary | 18.3 |
| veloctl binary | 14.5 |
| Data directory (/var/lib/veloos) | 0.1 |

PSS divides shared pages between processes, so it is the fair per-process
number. containerd starts one shim per running container; shims are
reported separately from velod.
