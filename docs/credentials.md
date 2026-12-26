# Credentials, files & secrets

## Credentials

```toml
[vm.runner.inject.credentials]
"runner.token" = "/etc/spawnah/runner-token"
```

Each entry names a [systemd credential](https://systemd.io/CREDENTIALS/) and
the file on the host that holds its value. A relative path is taken from the
spec's directory, and `~` is the home of whoever runs spawnah, through `sudo`
included. The guest finds the value in `/run/credentials/@system/`, and
a service there takes it with `ImportCredential=` or `LoadCredential=`.

- The file is read every time the VM starts, so the guest gets a new value at
  its next start. `plan` sees a changed name or path and never the content: it
  shows no change when only the file's content differs.
- spawnah does not read or copy the file. The value is in no unit, no plan and
  no command line (checked with systemd 262).
- The path is one of the VM's settings: moving the file, or the spec beside
  it, restarts the VM at the next `up`.
- The file must exist when the VM starts, or the VM does not start. `up` checks
  that it does.
- The names spawnah and systemd-vmspawn set themselves, such as
  `system.hostname`, are refused here.

A credential can also come from a command, for a value that must be new at
every start, such as a token that works once:

```toml
[vm.runner.inject.credential_commands]
"runner.token" = ["/usr/local/bin/mint-runner-token", "--repo", "example/app"]
```

- The command is a list of words, the first the program's full path. The
  program, and every directory above it, must be root's own and writable by
  nobody else, as written and where any link in the path leads: `up` refuses
  one that another user could change, since it is run as root. It runs on the
  host as root, with no shell, before every start of the VM: at `up`, at boot,
  and whenever systemd starts the VM again: an ephemeral VM's, or one with
  `restart = "always"`, after its guest powers off.
- What it prints is the value, less one newline at the end. It has 30 seconds.
  If it fails, prints nothing or runs out of time, the VM does not start and
  is tried again, unless it has `restart = "never"`: that one stays down until
  `spawnah up` or `systemctl start`.
- A VM in trouble is tried again more slowly the longer the trouble lasts:
  every few seconds for the first minute, then every 20 seconds or so, then
  once a minute, and after half an hour once every five minutes. Trouble is
  a command that fails, or a VM that stops within ten seconds of starting,
  as when `systemd-vmspawn` cannot run it: without this a new value, which
  may be a token that works once, would be made every few seconds for ever.
  It is over when the VM has stayed up for ten seconds.
- Nothing gives up, so the VM comes up by itself when what was wrong is put
  right. `spawnah up` tries at once, whatever went before.
- A VM with such a command waits 5 seconds before any restart, an ephemeral
  VM's included.
- A reboot inside the guest is not a start: the guest keeps the value it has.
- The command runs with systemd's bare environment: no `HOME`, and a short
  `PATH`. A tool that reads its login from your home needs telling where,
  which `[vm.NAME.inject.credential_env]` is for: a table of variables given
  to every credential command of the VM, and to nothing else.

  ```toml
  [vm.runner.inject.credential_env]
  HOME          = "/var/lib/mint"
  GH_CONFIG_DIR = "/etc/gh"
  ```

  A value is taken as written: `~` and `$PATH` in it stay as they are, and a
  `PATH` set here replaces the command's. Do not put a token or a password
  here. The values are in the VM's unit, which anyone on the host can read.
- It also runs with a `/var/tmp` of its own: empty, in memory, a tenth of the
  host's RAM at most, and gone when the command ends. A command that pulls a
  container image, or keeps a cache there, wants another place for it.
- The value is held in memory on the host, readable by root only, for as long
  as the VM runs. The command's words are in the VM's unit, and what it prints
  as errors is in the journal, which others on the host can read: keep secrets
  out of both.

## Files

```toml
[vm.web.inject.files]
"/etc/motd" = "motd"
"/etc/app/app.conf" = "~/lab/app.conf"
```

Each host file is written to its path in the guest at every boot, over what
is there, a link included, with the host file's mode, owned by root;
directories on the way are made. It is for a few small files a template
should not hold, such as a VM's own configuration. They go to the guest as
the `tmpfiles.extra` credential, which its `systemd-tmpfiles` reads at
boot, so the image needs nothing of spawnah's.

- They are as `inject.credentials` are: read as root every time the VM
  starts, so a restart is enough for the guest to have what a file holds
  now. `plan` sees a changed path and never the content. `up` checks that
  each is there; one that is not there when the VM starts keeps it from
  starting, and says why in its unit's journal.
- What they hold is in no unit, plan or command line: only root can read it
  on the host, and only root in the guest, in `/run/credentials/@system/`.
- They may be about 26 KiB in all: `up` refuses more. A VM's credentials
  go to it in its firmware's tables, in base64, which have room for about
  40 KiB of them; past that the guest is given none of them, its SSH keys
  and hostname included. Put what is larger in the image.
- A path under `/usr` is read-only in a bootc guest and is not written.
- `inject.credentials` cannot have a `tmpfiles.extra` of its own as well:
  put those lines in a file here, or the files in those lines.

## Secrets

A secret that sits on the host as a plain file is in every backup and disk
image of the host. spawnah takes files encrypted with
[`systemd-creds`](https://www.freedesktop.org/software/systemd/man/latest/systemd-creds.html)
wherever it takes a secret, and has systemd decrypt them in memory when they
are used. Such a file is named `*.cred`, and for a guest's credential and for
`auth_file` the name is what says so: a plain file named `x.cred` stops the
VM starting, and an encrypted one named otherwise is passed on as it is,
encrypted.

```sh
(umask 077; systemd-creds encrypt --name=gh.pat --tpm2-pcrs= - /etc/spawnah/gh-pat.cred)   # the secret on standard input
```

`--name` has to be the name the file is used under in the spec: systemd
refuses a file encrypted for another name. With `--tpm2-pcrs=` the file is
bound to the host's TPM and to nothing about what the host has booted, so an
update of the host does not make it unreadable; left out, it is bound to
Secure Boot's state as well. The file also needs the host's own key,
`/var/lib/systemd/credential.secret`, to be read. `systemd-creds` writes
the file for anyone to read, which matters on a host with no TPM, where that
key is all that protects it: hence the `umask`.

- **For a credential command**: `[vm.NAME.inject.secrets]` maps names to
  encrypted files. The command finds each as a file,
  `$CREDENTIALS_DIRECTORY/NAME`. They are not passed to the guest. Several
  VMs can name the same file, under the one name it was encrypted for.

  ```toml
  [vm.runner1.inject.secrets]
  "gh.pat" = "/etc/spawnah/gh-pat.cred"
  [vm.runner1.inject.credential_commands]
  "runner.token" = ["/usr/local/bin/mint-runner-token", "runner1"]
  ```

- **For the guest**: a file under `inject.credentials` whose name ends
  `.cred` is decrypted and passed to the guest as that credential.
- **For a container**: one under `credentials`, likewise, or under
  [`env_files`](containers.md#variables-from-files) for a program that takes
  it only from its environment, or that does not run as root in the
  container.
- **For pulling images**: an `auth_file` whose name ends `.cred` is decrypted
  into a file in memory for the length of the command, for root only, and
  removed when the command ends. `--name` does not matter for it. `plan` as
  an ordinary user cannot decrypt it and says that it could not check the
  images; `up` and `refresh` stop if they cannot, and `plan` as root says
  that `up` would.

What this protects and what it does not:

- The plain text is never in a file on disk, a unit, a command line or,
  but for `env_files`, an environment variable. It is in memory, in files only root can read: a
  VM's while the VM runs, the login for pulling while a command runs.
- `up` tries each encrypted file before it stops anything, so a file that
  will not decrypt, or was encrypted under another name, is said then and
  not found at the VM's next start. `plan` tries them as well when it is run
  as root. One that stops decrypting later, after a
  TPM reset for instance, keeps the VM from starting, and `status` says so.
- Root on the host can decrypt everything: this keeps secrets out of
  backups, images and stray reads, not from the host's administrator.
- On a host with no TPM, `systemd-creds` uses a key kept on the host's disk
  instead, and the file is then only as safe as that disk.
- A host that is rebuilt, or whose TPM is reset, cannot read the files:
  encrypt them again.
