# Bounded desktop preparation — 0.2.8-dev

## Operator choice

The owner approved unattended use of the home Mac. This release adds power
preparation, not automatic login or an unlock service. It never collects/stores
passwords, changes FileVault, grants TCC permissions, edits lock policy, or sends
input to a login screen. Explicit/manual locking remains an authentication gate.

During implementation, macOS `sysadminctl -screenLock status` reported a
300-second delay. The older `com.apple.screensaver` preferences still reported
askForPassword=1 and askForPasswordDelay=0; those older values are not the source
of truth for the effective policy. The authorized `sysadminctl -screenLock off`
attempt returned `Password is required!`, followed by the same 300-second status.
The GUI backend reported that the session was already locked. Therefore the
operator still needs to unlock once and choose Never for the password-after-
display-off setting in System Settings > Lock Screen, authenticating locally.
Do not claim unattended locking is disabled based on an exit code or a defaults
write. No password should be pasted into a chat or an operation log.

## Existing tool contracts

No new MCP tool names or input fields are introduced. Safety annotations remain
unchanged: passive computer_observe calls do not wake the display or hold it on.

- `computer_observe tool=display_status`: native session/lock metadata and the
  current host's hold for this work. It does not capture or assert screen power.
- `computer_act tool=prepare_desktop arguments={"hold_seconds":300}`: no prior
  observation is needed. Validates the work, local pause, desktop ownership and
  unlocked session; records intent, requests display wake and a bounded hold,
  then captures through the configured Peekaboo/native backend. A successful
  screenshot, not process creation, establishes `desktop_ready`.
- `computer_act tool=release_desktop`: releases only this work's display hold
  and owned desktop lease. Does not force screen sleep or release other holds.
- `computer_observe tool=help arguments={"tool":"prepare_desktop"}` (or the other
  names above) returns the contract. General Peekaboo help links to these modes.

Default hold: 300 seconds. Valid range: 1..900 seconds. For a long GUI task,
renew explicitly with a NEW operation ID before expiration. The same operation
ID returns its recorded, explicitly historical result without waking again or
replaying an old image. Use a fresh observation before subsequent app input.
Call release_desktop when finished; ordinary file/code tasks need no display.
If a screenshot is refused, release the acquired hold and retain error evidence.
No automatic backend switching or automatic replay of input is performed.

## Power implementation

Uses the system `/usr/bin/caffeinate -d -i -u -t SECONDS -w HOST_PID`, without a
shell or privileged helper. Apple's documented -u assertion lights an idle
screen; -d/-i temporarily prevent idle display/system sleep. Both a timeout and
host-process exit bound assertion lifetime. The host keeps process handles only
in memory, never kills a PID loaded from old state, and watches the existing
local PAUSED sentinel to release assertions promptly. At most 16 simultaneous
work holds are admitted. Existing native-helper inspection supplies lock state;
it does not replace the configured screenshot backend or its permissions.

Physical display wake, automatic screen saver behavior, locked sessions,
permissions, and whole-computer sleep are distinct. A stopped/asleep host cannot
execute its own MCP tool. Power-on after reboot or FileVault preboot is outside
this feature. No always-on daemon or permanent display assertion is installed.

Apple references:
- https://developer.apple.com/documentation/iokit/kiopmassertiontypepreventuseridledisplaysleep
- https://github.com/apple-oss-distributions/PowerManagement/blob/main/caffeinate/caffeinate.8
- https://support.apple.com/guide/mac-help/mchlp2270/mac
