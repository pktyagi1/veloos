# VeloOS workload qualification

velod 1.0.0, containerd v2.1.0, 2 vCPU, 1979 MiB RAM, Debian GNU/Linux 12 (bookworm), 2026-11-27T15:58:42Z

50 containers on the default network: 3 write 1 MiB of random data at random offsets with fsync to their own 128 MiB managed volume, continuously (CPU limit 0.5 each); wl-50 traps SIGTERM and is restarted during the soak; the rest run sleep.

- Running containers (including matrix-keepalive): 51; VeloOS shims: 51
- Host used memory with the workload: 684 MiB
- velod writes in 60s without API activity: 0 bytes to storage, 9679 write system calls

## Interactive latency under sustained volume writes

40 sequential rounds; wl-01 completed 445 fsynced 1 MiB writes meanwhile.

| Operation | Samples | Failed | p50 ms | p95 ms | Max ms |
|---|---|---|---|---|---|
| list | 40 | 0 | 170 | 260 | 290 |
| inspect | 40 | 0 | 30 | 50 | 70 |
| exec | 40 | 0 | 130 | 240 | 390 |
| host | 40 | 0 | 20 | 30 | 40 |
| console | 40 | 0 | 20 | 30 | 40 |
| run | 50 | 0 | 1880 | 2450 | 5350 |

## 600s soak

103 rounds of list, inspect, exec, host info and console page, 5 s apart; a short-lived container ran and was deleted every 6 rounds and wl-50 was restarted every 30 rounds.

| Operation | Samples | Failed | p50 ms | p95 ms | Max ms |
|---|---|---|---|---|---|
| list | 103 | 0 | 160 | 250 | 370 |
| inspect | 103 | 0 | 30 | 50 | 70 |
| exec | 103 | 0 | 130 | 260 | 340 |
| host | 103 | 0 | 20 | 30 | 30 |
| console | 103 | 0 | 20 | 30 | 40 |
| churn-run | 17 | 0 | 2060 | 2350 | 2350 |
| churn-delete | 17 | 0 | 140 | 280 | 280 |
| restart | 3 | 0 | 940 | 1680 | 1680 |

- wl-01: 22017 fsynced 1 MiB writes during the soak
- wl-02: 22078 fsynced 1 MiB writes during the soak
- wl-03: 22108 fsynced 1 MiB writes during the soak
- Automatic container restarts: 0
- velod PSS median: 31 MiB at 50-150s, 30 MiB at 500-600s; maximum 32 MiB
- velod open files median: 112 then 113; maximum 113
- containerd PSS maximum: 66 MiB
- Lowest MemAvailable: 1253 MiB
- velod PID unchanged: yes
