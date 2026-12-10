#!/bin/sh
# What the tmpfiles.d file makes at boot, made now; a sysext needs neither.
systemd-tmpfiles --create spawnah.conf || :
