# VeloOS footprint report

- Host: Rocky Linux 9.9 (Blue Onyx), kernel 5.14.0-741.22.1.el9_9.x86_64, x86_64, 2 CPUs, 1771.1 MiB RAM
- containerd v2.2.1; image `docker.io/library/busybox:1.37`; network `none`
- Each row: settle 10s, then velod CPU averaged over 20s; memory in MiB
- Test counts are additional to existing workloads; daemon and shim memory includes those workloads
- velod RSS/PSS before this script's login: 27.1 / 27.1 MiB
- velod RSS/PSS immediately after login: 25.4 / 25.4 MiB
- velod peak RSS before/after image pull: 91.3 / 91.3 MiB
- Peak RSS is the lifetime high-water mark, including password hashing, not current idle memory

| Test containers added | velod RSS | velod PSS | velod peak RSS | velod CPU % | containerd PSS | VeloOS shims | Shims PSS total | PSS per shim |
|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| 0 | 28.2 | 28.2 | 91.3 | 0.10 | 57.6 | 1 | 12.7 | 12.7 |
| 10 | 30.4 | 30.4 | 91.3 | 0.35 | 58.3 | 11 | 66.1 | 6.0 |

| Disk | MiB |
|---|---:|
| velod binary | 18.3 |
| veloctl binary | 14.5 |
| Data directory (/var/lib/veloos) | 0.1 |

PSS divides shared pages between processes, so it is the fair per-process
number. containerd starts one shim per running container; shims are
reported separately from velod.
