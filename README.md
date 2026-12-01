# Librescoot Alarm Service

Part of the [Librescoot](https://librescoot.org/) open-source platform.

## Overview

`alarm-service` implements the vehicle alarm state machine. It consumes vehicle, settings, button, and motion events from Redis/Valkey; publishes alarm status; and sends horn, blinker, and power commands through Redis queues. It does not program the BMX055 directly: [`motion-service`](../motion-service/README.md) owns the sensor and supplies motion events and a hibernation-preparation RPC.

## Capabilities

- Arms after the vehicle enters `stand-by`, with a five-second arming delay.
- Escalates motion, configured button, handlebar, or unauthorized seatbox events through level 1 and level 2 alarm states.
- Drives hazard lights and, when enabled, a 400 ms on/off horn pattern through vehicle command queues.
- Tracks the last state-changing trigger source and time in the `alarm` hash.
- Coordinates hibernation with motion-service and holds a power-manager inhibitor while arming, responding to triggers, handling authorized seatbox access, or waiting for motion-service to confirm its hibernation profile.
- Supports persistent settings and explicit command-line overrides.

## Operation and interfaces

### State machine

The primary status values published as `alarm.status` are `disabled`, `disarmed`, `delay-armed`, `armed`, `level-1-triggered`, `level-2-triggered`, and `seatbox-access`.

When armed, a motion or enabled input trigger starts an alarm episode. The hazard cue and optional short first-trigger alarm wait 750 milliseconds, allowing an in-progress keycard or phone authentication to disarm the vehicle first; disarming during that grace period cancels the cue.

- `alarm.l1-cooldown`, labelled "L2 Escalation Delay", is the minimum delay before another motion or input trigger can start the full alarm (default two seconds). Earlier triggers reset quiet time but do not escalate. Unauthorized seatbox opening bypasses the delay.
- `alarm.quiet-time`, labelled "Quiet Time Before Rearming", ends an episode after that many seconds without an accepted trigger (default 30, advanced setting, range 1-300). Each accepted trigger resets the timer throughout L1, a full alarm burst, or the silent wait between bursts. Disabled or suppressed trigger sources do not reset it. Live changes recalculate the deadline from the last disturbance.
- `alarm.duration`, labelled "Full Alarm Burst Duration", controls each L2 horn/hazard burst (default 30 seconds). Disturbances during a burst reset quiet time without extending the burst. If quiet time has elapsed, the completed burst returns directly to armed; otherwise outputs stay off while waiting for another disturbance or quiet expiry. A new disturbance during this silent wait starts another burst. There is no automatic second burst, fixed 50-second wait, or extra arming delay after quiet expiry.

An episode is capped at six full alarm bursts. If the final burst ends before quiet time has elapsed, the alarm disarms for the existing five-minute safety cooldown and then re-arms. Leaving stand-by normally disarms the alarm until the scooter is parked again. A runtime disarm remains in effect until the next park cycle, hibernation starts, or eight hours elapse.

Handlebar triggers are disabled by default. When enabled, the service ignores the initial field value after startup, suppresses handlebar inputs for 90 seconds after arming, and requires `handlebar:position` to remain `off-place` for one second. These guards do not apply to motion, buttons, or seatbox triggers.

### Redis/Valkey contract

The service connects to `--redis` (default `localhost:6379`). It uses Redis/Valkey hash-watch notifications for `vehicle`, `settings`, `power-manager`, and `usb`; publishers must use the matching hash notification mechanism.

| Interface | Direction | Contract |
|---|---|---|
| `vehicle` hash | reads | `state`, `seatbox:lock`, `handlebar:lock-sensor`, and `handlebar:position`; `seatbox:opened` represents an authorized opening. |
| `settings` hash | reads; CLI overrides write | `alarm.enabled`, `alarm.honk`, `alarm.duration`, `alarm.seatbox-trigger`, `alarm.hairtrigger`, `alarm.hairtrigger-duration`, `alarm.l1-cooldown`, `alarm.quiet-time`, `alarm.trigger.motion`, `alarm.trigger.buttons`, and `alarm.trigger.handlebar`. |
| `power-manager` hash | reads | `state` controls hibernation preparation while the alarm is armed. |
| `usb` hash | reads | `mode` of `ums` or `ums-by-dbc` suppresses the alarm for the duration of the mass-storage session. |
| `motion:interrupt` | subscribes | JSON object with `type`, millisecond `timestamp`, and optional `engine`; normally published by motion-service. |
| `motion` hash | reads and consumes | `wake-cause` is a one-shot millisecond timestamp. A valid value less than 30 seconds old is deleted after consumption. |
| `buttons` | subscribes | `brake:left:on`, `brake:right:on`, `horn:on`, or `seatbox:on` are input triggers when button triggering is enabled. |
| `alarm` hash | publishes | `status`, `trigger:source`, `trigger:timestamp` (UTC RFC3339), and `alarm-active`. |
| `scooter:horn`, `scooter:blinker` | pushes | Horn `on`/`off`; blinkers `both`/`off`. |
| `scooter:power` | pushes | `hibernate-manual` after the wake cooldown. |
| `power:inhibits` hash and channel | writes/publishes | Inhibitor with ID `alarm-active`: `block` while arming, alarming, or in seatbox access; `block-except-last-ditch` while preparing motion-service for hibernation. Add/remove notifications use `power:inhibits`. |

### USB mass-storage sessions

While `usb.mode` reads `ums` or `ums-by-dbc`, the state machine is held in `disarmed`: any transition that would arm the alarm or escalate a trigger is redirected there, an alarm already sounding is stopped, and the post-alarm cooldown does not re-arm. Plugging and unplugging the cable at the MDB shakes the vehicle enough to trip the motion engine, and that work is authorized. When the mode returns to `normal`, an enabled alarm on a scooter in stand-by re-arms through the usual five-second `delay_armed` window.

`motion-service` derives its profile from `alarm.status` and `power-manager.state`. Before an armed scooter hibernates, alarm-service calls method `prepare-hibernation` on `motion:rpc`; motion-service must confirm that it has programmed `armed-hibernation`. Until it confirms, alarm-service holds a `block-except-last-ditch` inhibitor, which keeps ordinary suspend and hibernation from proceeding with an unconfirmed sensor configuration. A failed RPC is retried after 1 s, doubling up to 30 s, for as long as hibernation is imminent and the alarm armed. Confirmation releases the hold; so does hibernation being cancelled or the alarm leaving the armed state, which also stops the retries. pm-service's automatic last-ditch hibernation does not wait for this hold, because the auxiliary battery takes priority over the stricter wake threshold.

### Alarm commands

Commands are strings pushed onto Redis list `scooter:alarm`:

```sh
redis-cli LPUSH scooter:alarm enable
redis-cli LPUSH scooter:alarm disable
redis-cli LPUSH scooter:alarm arm
redis-cli LPUSH scooter:alarm disarm
redis-cli LPUSH scooter:alarm stop
redis-cli LPUSH scooter:alarm start:30
```

`enable` and `disable` write `settings.alarm.enabled`; disabling persists until an explicit enable. `stop` silences a running alarm and returns it to the armed state after the five-minute post-alarm cooldown. `disarm` also silences a running alarm, but keeps the enabled alarm disarmed until the scooter is next parked, hibernation starts, or eight hours elapse. `arm` and `disarm` do not change the persistent setting. `start:<seconds>` directly starts the horn/blinker controller.

## Configuration

All flags are optional:

```text
--redis ADDRESS
--log-level debug|info|warn|error
--alarm-enabled BOOL
--alarm-duration SECONDS
--horn-enabled BOOL
--seatbox-trigger BOOL
--hair-trigger BOOL
--hair-trigger-duration SECONDS
--l1-cooldown SECONDS
--quiet-time SECONDS
--version
```

Only explicitly supplied setting flags write their associated `settings.alarm.*` field at startup; unset flags do not replace the value already in Redis. `--log-level` and `--redis` are runtime-only. The defaults are alarm enabled, 30-second level-2 alarm duration, horn disabled, seatbox trigger enabled, hair trigger disabled, three-second hair-trigger duration, two-second L2 escalation delay, and 30-second quiet time before rearming. Existing saved settings take precedence over defaults. `--l1-cooldown` and the corresponding setting retain their identifiers for compatibility.

## Build and test

Requires Go and the dependencies declared in `go.mod`.

```sh
make build        # static Linux ARMv7 binary: bin/alarm-service
make build-host   # host binary: bin/alarm-service
make test
make lint         # requires golangci-lint
```

`make run`, `make fmt`, `make deps`, and `make clean` are also available.

## Deployment and runtime dependencies

The Yocto package installs `/usr/bin/alarm-service` and systemd unit `librescoot-alarm.service`. The shipped unit starts after and wants `valkey.service` and `librescoot-motion.service`, passes `--redis=localhost:6379`, and runs as root.

It requires a functioning Redis/Valkey instance, vehicle services that consume the horn and blinker queues, a compatible power-manager inhibitor consumer, and motion-service for motion detection and hibernation coordination. It handles `SIGINT` and `SIGTERM` for orderly shutdown.

## Operational and security notes

- Alarm configuration and command queues can change vehicle signalling and power behaviour. Limit Redis/Valkey access to trusted local services and administrators.
- `alarm.trigger.motion=false` suppresses alarm escalation only; it does not prevent a motion interrupt from waking the platform.
- `alarm.trigger.buttons` and `alarm.trigger.handlebar` govern only their respective sources. Review the published `alarm.trigger:source` and `alarm.trigger:timestamp` when diagnosing a trigger.
- The service clears its own stale `power:inhibits` entry at startup and releases it during shutdown, but power management must also tolerate service failure.

## License

This project is licensed under the [Creative Commons Attribution-NonCommercial-ShareAlike 4.0 International License](LICENSE).

Made with ❤️ by the Librescoot community
