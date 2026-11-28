# VeloOS footprint report

- Host: Debian GNU/Linux 13 (trixie), kernel 6.12.118+deb13-cloud-amd64, x86_64, 2 CPUs, 1974.2 MiB RAM
- containerd v2.2.1; image `docker.io/library/busybox:1.37`; network `none`
- Each row: settle 10s, then velod CPU averaged over 20s; memory in MiB
- Test counts are additional to existing workloads; daemon and shim memory includes those workloads
- velod RSS/PSS before this script's login: 27.7 / 27.7 MiB
- velod RSS/PSS immediately after login: 26.0 / 26.0 MiB
- velod peak RSS before/after image pull: 91.7 / 91.7 MiB
- Peak RSS is the lifetime high-water mark, including password hashing, not current idle memory

| Test containers added | velod RSS | velod PSS | velod peak RSS | velod CPU % | containerd PSS | VeloOS shims | Shims PSS total | PSS per shim |
|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| 0 | 27.5 | 27.5 | 91.7 | 0.15 | 59.3 | 1 | 12.6 | 12.6 |
| 10 | 31.6 | 31.6 | 91.7 | 0.95 | 60.3 | 11 | 64.5 | 5.9 |

| Disk | MiB |
|---|---:|
| velod binary | 18.3 |
| veloctl binary | 14.5 |
| Data directory (/var/lib/veloos) | 0.2 |

PSS divides shared pages between processes, so it is the fair per-process
number. containerd starts one shim per running container; shims are
reported separately from velod.
