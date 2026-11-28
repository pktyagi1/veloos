# VeloOS workload qualification

velod 1.0.0, containerd v2.1.0, 2 vCPU, 1978 MiB RAM, Alpine Linux v3.22, 2026-11-28T04:39:49Z

50 containers on the default network: 3 write 1 MiB of random data at random offsets with fsync to their own 128 MiB managed volume, continuously (CPU limit 0.5 each); wl-50 traps SIGTERM and is restarted during the soak; the rest run sleep.

- Running containers (including matrix-keepalive): 51; VeloOS shims: 51
- Host used memory with the workload: 654 MiB
- velod writes in 600s without API activity: 0 bytes to storage; 107265 write system calls, including socket IPC with containerd
- containerd writes in the same 600s: 0 bytes to storage

## Interactive latency under sustained volume writes

100 sequential rounds; wl-01 completed 886 fsynced 1 MiB writes meanwhile.

| Operation | Samples | Failed | p50 ms | p95 ms | Max ms |
|---|---|---|---|---|---|
| list | 100 | 0 | 140 | 180 | 230 |
| inspect | 100 | 0 | 20 | 30 | 50 |
| exec | 100 | 0 | 100 | 330 | 470 |
| host | 100 | 0 | 10 | 20 | 20 |
| console | 100 | 0 | 10 | 10 | 20 |
| run | 50 | 0 | 1870 | 2210 | 2980 |

## 7200s soak

1234 rounds of list, inspect, exec, host info and console page, 5 s apart; a short-lived container ran and was deleted every 6 rounds and wl-50 was restarted every 30 rounds.

| Operation | Samples | Failed | p50 ms | p95 ms | Max ms |
|---|---|---|---|---|---|
| list | 1234 | 0 | 160 | 310 | 560 |
| inspect | 1234 | 0 | 30 | 50 | 100 |
| exec | 1234 | 0 | 120 | 380 | 820 |
| host | 1234 | 0 | 20 | 30 | 70 |
| console | 1234 | 0 | 10 | 20 | 40 |
| churn-run | 205 | 0 | 2080 | 2650 | 12200 |
| churn-delete | 205 | 0 | 120 | 420 | 620 |
| restart | 41 | 0 | 940 | 1540 | 1760 |

- wl-01: 227419 fsynced 1 MiB writes during the soak
- wl-02: 227499 fsynced 1 MiB writes during the soak
- wl-03: 227879 fsynced 1 MiB writes during the soak
- Automatic container restarts: 0
- velod PSS median: 30 MiB at 600-1800s, 30 MiB at 6000-7200s; maximum 32 MiB
- velod open files median: 113 then 113; maximum 113
- containerd PSS maximum: 64 MiB
- Lowest MemAvailable: 1213 MiB
- velod PID unchanged: yes
