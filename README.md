# spawnah

Declarative virtual machines and virtual networks on Linux, built on `systemd-vmspawn`.

Describe VMs and networks in one TOML file; `spawnah` makes the host match it.

```
spawnah plan      # show what would change
spawnah up        # create or update
spawnah down      # stop, keep disks
spawnah destroy   # remove everything in the project
```

See [`examples/lab.toml`](examples/lab.toml).

Status: early development.
