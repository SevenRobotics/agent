# AMR service rollout

Use the robot login that owns the checkout at `/home/<login>/agent`. Build on the AMR. Stop the manually launched agent before starting the service. For an upgrade, stop the existing unit first and save its binary and configuration for rollback.

The joystick producer must send an AMQP field-table header named `sent_at_ms` as a signed 64-bit integer containing Unix epoch milliseconds. Keep the robot and producer clocks synchronized. The receiver discards missing, invalid, future and older-than-250-ms commands. Have the broker operator set a 250 ms message TTL on the joystick queue only, preserving existing broker policies. Tasks use manual acknowledgments and can be redelivered if the connection drops after ROS publication.

Run from the repository root. On first install, copy the robot's configured YAML files, including its actual agent ID and broker settings.

```sh
go build -o /tmp/amr-telemetry-agent ./telemetry
sudo install -d -m 0750 -o root -g "$(id -gn)" /etc/amr-telemetry
sudo install -m 0640 -o root -g "$(id -gn)" config/*.yml /etc/amr-telemetry/
sudo install -m 0755 /tmp/amr-telemetry-agent /usr/local/bin/amr-telemetry-agent
sudo install -m 0644 deploy/telemetry-agent@.service /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now "telemetry-agent@$USER.service"
journalctl -fu "telemetry-agent@$USER.service"
```

For subsequent releases, preserve the installed YAML and copy the current binary to a backup before replacing it. To roll back, stop the unit, restore the matching binary, checkout and config, and start the same unit.

After an upgrade, check the running unit's `ExecStart` with `systemctl show -p ExecStart "telemetry-agent@$USER.service"`. A checkout update alone leaves the installed executable in place. Build from the repository root, install the new executable at the service's configured path, and restart that unit. Check recent entries with `journalctl -u "telemetry-agent@$USER.service" --since "15 minutes ago" --no-pager`. The startup line reports the built revision for comparison with `git rev-parse HEAD`. During a broker outage, expect `Waiting for dependencies` followed by `ROS master and RabbitMQ ready` when both are reachable.

## Manual acceptance

When `/internet_info` is listed in `telemetry_topics.yml`, the agent uses the AMR's `ping` executable to probe `internet_ping_target` every five seconds. The default IP is `1.1.1.1`. The existing RabbitMQ route carries a `std_msgs/String` protobuf with JSON fields `signal_dbm`, `ping_ms`, and `packet_loss_percent`. Check the queue with no ROS publisher on `/internet_info`, then use a nonresponding target while RabbitMQ stays reachable and verify that `packet_loss_percent` becomes `100` and `ping_ms` becomes `-1`. Signal is the strongest dBm reading from `iw` with a fallback to `/proc/net/wireless`. A value of `-127` means signal is unavailable, such as on an Ethernet-only AMR. The probe keeps running while ROS Master or RabbitMQ is down. Publishing requires RabbitMQ and resumes with the next measurement after reconnection. To check ROS independence, stop ROS Master while RabbitMQ remains available and confirm internet measurements continue.

- Boot once with ROS unavailable and once with RabbitMQ unavailable. After recovery, check ROS registrations and broker consumers for one worker per configured topic or receiver.
- Restart each dependency during operation. Also interrupt the network without a clean TCP close. Check that all workers stop, backoff continues during the outage, and fresh workers start after reconnection. Repeat several times.
- Start a configured topic late, then remove its publisher. Verify unrelated telemetry and task consumption continue. Exercise a single unavailable queue and restore it.
- Confirm fresh telemetry resumes with no agent-side replay, queued tasks reach the intended ROS subscriber, and joystick deliveries with stale or missing timestamps produce no ROS message. Use the robot's approved commissioning setup for command checks.
- Stop the service and confirm its ROS nodes and AMQP consumers disappear. Verify crash restart, boot startup and journal output during a controlled commissioning window.
