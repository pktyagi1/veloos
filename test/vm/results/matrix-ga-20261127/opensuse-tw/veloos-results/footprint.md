# VeloOS footprint report

- Host: openSUSE Tumbleweed, kernel 7.3.5-1-default, x86_64, 2 CPUs, 1964.8 MiB RAM
- containerd v2.2.1; image `docker.io/library/busybox:1.37`; network `none`
- Each row: settle 10s, then velod CPU averaged over 20s; memory in MiB
- Test counts are additional to existing workloads; daemon and shim memory includes those workloads
- velod RSS/PSS before this script's login: 28.6 / 28.5 MiB
- velod RSS/PSS immediately after login: 26.6 / 26.6 MiB
- velod peak RSS before/after image pull: 91.5 / 91.5 MiB
- Peak RSS is the lifetime high-water mark, including password hashing, not current idle memory

| Test containers added | velod RSS | velod PSS | velod peak RSS | velod CPU % | containerd PSS | VeloOS shims | Shims PSS total | PSS per shim |
|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| 0 | 30.6 | 30.6 | 91.5 | 0.15 | 66.9 | 1 | 12.5 | 12.5 |
| 10 | 32.4 | 32.4 | 91.5 | 0.45 | 66.6 | 11 | 65.3 | 5.9 |

| Disk | MiB |
|---|---:|
| velod binary | 18.3 |
| veloctl binary | 14.5 |
| Data directory (/var/lib/veloos) | 0.1 |

PSS divides shared pages between processes, so it is the fair per-process
number. containerd starts one shim per running container; shims are
reported separately from velod.
