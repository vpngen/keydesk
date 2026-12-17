# PRO turn ON/OFF

Mirror of `turnon-vip` for PRO: stores the PRO state the ministry decided
(`brigadier_pro` / `ckpro`) in the brigade storage. The keydesk reflects it in
the JWT claims `pro` (features on), `pro_state` and `pro_until`.

## Usage

`/opt/vgkeydesk/turnon-pro [options] -on|-off [-state <state>] [-until <time>]`

* `-id` - (for test only) brigade id (base32 format)
* `-d` - (for test only) directory with brigade files, default is `/home/<BrigadeID>`
* `-on` - turn PRO on; `-state trial` or `-state paid` (default `paid`)
* `-off` - turn PRO off; `-state expired` or `-state cancelled` keep the reason and the
  end date visible to the brigadier, no state (default) leaves no trace
* `-state` - `trial | paid | expired | cancelled`, must match the action
* `-until` - end of the trial or paid period, RFC 3339 (`2026-12-16T10:00:00Z`) or a date
  (`2026-12-16`, start of that day UTC); optional, open-ended without it

Every call caps the monthly quota of all keys at the brigade default.

Over SSH the command is exposed as `proon` / `prooff` (see
`cmd/sshcmd/ssh_spawner_command.sh`), same as `vipon` / `vipoff` for VIP; the dispatcher
appends `-on` / `-off`, so the realm sends `proon -id <id> -state trial -until <time>`.
