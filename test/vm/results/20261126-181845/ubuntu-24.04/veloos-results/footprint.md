# VeloOS footprint report

- Host: Ubuntu 24.04.5 LTS, kernel 6.8.0-147-generic, x86_64, 2 CPUs, 1967.6 MiB RAM
- containerd v2.2.1; image `docker.io/library/busybox:1.37`; network `none`
- Each row: settle 10s, then velod CPU averaged over 20s; memory in MiB
- velod peak RSS before/after image pull: 156.8 / 157.1 MiB

| Containers | velod RSS | velod PSS | velod peak RSS | velod CPU % | containerd PSS | VeloOS shims | Shims PSS total | PSS per shim |
|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| 0 | 157.4 | 157.4 | 157.4 | 0.10 | 53.3 | 1 | 10.4 | 10.4 |
| 10 | 158.2 | 158.2 | 158.2 | 0.35 | 54.8 | 11 | 43.1 | 3.9 |

| Disk | MiB |
|---|---:|
| velod binary | 18.3 |
| veloctl binary | 14.5 |
| Data directory (/var/lib/veloos) | 0.2 |

PSS divides shared pages between processes, so it is the fair per-process
number. containerd starts one shim per running container; shims are
reported separately from velod.
