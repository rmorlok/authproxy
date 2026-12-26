---
title: React to resource changes
description: Follow AuthProxy's resource event stream from a host backend, forward events to a queue such as Kafka, and recover when events have expired.
---

AuthProxy publishes an event whenever one of its resources changes. A host
backend can follow this stream to create its own record when a user connects an
account, start an onboarding campaign, or react to a connection that needs
attention. It doesn't have to poll each resource's list endpoint.

The host reads the stream over HTTP at its own pace and keeps its own position.
AuthProxy stores nothing about its readers, so several consumers can read the
stream independently.

```mermaid
flowchart LR
    AP["AuthProxy API"] -->|"1. read a page"| C["Host consumer"]
    C -->|"2. publish and wait for acknowledgement"| Q["Queue (Kafka)"]
    C -->|"3. save position"| P[("Position")]
    Q --> D["Host services"]
```

The order of steps 2 and 3 is what makes the consumer reliable. The position is
saved only once the queue has the events, so a crash can repeat events but never
lose them.

## Grant access

Give a dedicated host actor the `resource-events:list` permission:

```json
[
  {
    "namespace": "root.tenants.**",
    "resources": ["resource-events"],
    "verbs": ["list"]
  }
]
```

The stream shows which resources exist in those namespaces, when they changed and
which actor changed them, so don't grant it to end-user actors. It contains no
resource values. To look those up, the consumer also needs `get` on the resources
it reads. See [Permission resources and
verbs](/security/permission-resources-and-verbs/).

## Try it from the command line

[`ap resource-events tail`](/development/cli/#ap-resource-events-tail) prints
events as they happen, one JSON object per line:

```bash
ap resource-events tail --from latest --kind Connection
```

Create or change a connection, and its event appears:

```json
{"apiVersion":"authproxy.net/v1alpha1","kind":"ResourceEvent","metadata":{"sequence":"12457","occurredAt":"2026-12-19T15:04:05.123456Z","publishedAt":"2026-12-19T15:04:05.180112Z"},"resource":{"apiVersion":"authproxy.net/v1alpha1","kind":"Connection","id":"cxn_01example0000001","namespace":"root.tenants.tnt_42"},"changes":["created"],"actor":{"apiVersion":"authproxy.net/v1alpha1","kind":"Actor","id":"act_01example0000001"}}
```

The command suits exploring, scripts and audit logs. To forward events to a
queue, run your own consumer: the command saves its position once an event is
printed, not once a queue has accepted it.

## Forward events to Kafka

This consumer forwards connection events. It needs the `requests` and
`confluent-kafka` packages.

```python
import json
import os
import time

import requests
from confluent_kafka import Producer

EVENTS_URL = os.environ["AUTHPROXY_URL"] + "/api/v1/resource-events"
TOKEN_FILE = os.environ["AUTHPROXY_TOKEN_FILE"]
POSITION_FILE = "resource-events.position"
TOPIC = "authproxy.resource-events"

# Filters are sent when a position is taken, and are part of it after that.
FILTERS = {"kind": "Connection"}

# Where the first run starts: new events only.
START = {"from": "latest"}

# Idempotence keeps the producer's own retries from reordering events.
producer = Producer({
    "bootstrap.servers": os.environ["KAFKA_BROKERS"],
    "enable.idempotence": True,
})


class PositionExpired(Exception):
    """Events after the saved position are no longer available."""


def read_page(params):
    """Read one page, retrying failures that can pass."""
    delay = 1
    while True:
        try:
            with open(TOKEN_FILE) as file:
                token = file.read().strip()
            response = requests.get(
                EVENTS_URL,
                params=params,
                headers={"Authorization": f"Bearer {token}"},
                timeout=45,  # longer than the wait below
            )
            if response.status_code == 410:
                raise PositionExpired()
            if response.status_code < 500 and response.status_code != 429:
                response.raise_for_status()
                return response.json()
        except (requests.ConnectionError, requests.Timeout):
            pass
        time.sleep(delay)
        delay = min(delay * 2, 30)


def publish(events):
    """Publish events and return once Kafka has acknowledged all of them."""
    errors = []

    def on_delivery(error, _message):
        if error is not None:
            errors.append(error)

    for event in events:
        producer.produce(
            TOPIC,
            key=event["resource"]["id"],
            value=json.dumps(event),
            on_delivery=on_delivery,
        )
    if producer.flush(60) > 0 or errors:
        raise RuntimeError(f"Kafka did not accept every event: {errors}")


def load_position():
    try:
        with open(POSITION_FILE) as file:
            return file.read()
    except FileNotFoundError:
        return None


def save_position(position):
    """Replace the position in one step, so a crash can't leave half of it."""
    temporary = POSITION_FILE + ".tmp"
    with open(temporary, "w") as file:
        file.write(position)
        file.flush()
        os.fsync(file.fileno())
    os.replace(temporary, POSITION_FILE)


def resynchronize():
    """List the resources the host tracks and reconcile its records with them."""
    raise NotImplementedError("rebuild the host's records from AuthProxy")


def recover():
    """Replace an expired position once the host's records are rebuilt."""
    page = read_page({"from": "latest", **FILTERS})
    resynchronize()  # if this fails, the expired position stays saved
    position = page["metadata"]["continue"]
    save_position(position)
    return position


def main():
    position = load_position()
    while True:
        if position is None:
            params = {**START, **FILTERS, "limit": 500}
        else:
            params = {"continue": position, "wait": "30s", "limit": 500}
        try:
            page = read_page(params)
        except PositionExpired:
            position = recover()
            continue
        publish(page["items"])
        if page["metadata"]["continue"] != position:
            position = page["metadata"]["continue"]
            save_position(position)


if __name__ == "__main__":
    main()
```

Implement `resynchronize()` before you deploy this. Until then, an expired
position stops the consumer with an error, rather than letting it carry on with
records that have a gap. See [Recover from 410 Gone](#recover-from-410-gone).

The important parts:

- **`metadata.continue` is the position.** Treat it as opaque. Every response has
  one, including an empty page, and it can move without any events because the
  stream also contains events your filters exclude.
- **The filters travel inside it.** With `continue`, send only `limit` and
  `wait`. Changing `FILTERS` later has no effect on a saved position, so take a new
  one to change filters.
- **The first request doesn't wait.** Its position is needed at once. If the
  consumer waited and then crashed before saving, it would restart from a newer
  `latest` and miss what happened in between.
- **`wait=30s` replaces polling.** A request stays open until a matching event is
  published, so there is no need to sleep between requests. The HTTP timeout must
  be longer than the wait.
- **Failures.** Retry connection errors, `429` and `5xx` with a growing delay.
  Other `4xx` responses, such as `403`, won't go away by themselves, so let the
  consumer stop and alert.

Run one instance per saved position. If the position is in a database, saving it
in the same transaction as the work an event triggers makes that work happen
exactly once, without a queue.

To begin with everything still retained, rather than only new events, set `START`
to `{"after": "0"}`. The first page can then contain events, and it is published
before its position is saved, like any other. Neither start covers resources
that last changed before the retained events, so list those if the host needs
them.

## Remove duplicates

The consumer above delivers each event at least once. It repeats a page when it
stops between publishing it and saving the position.

`metadata.sequence` identifies an event and increases along the stream. The
example uses the resource ID as the Kafka key, so all events for one resource go
to one partition, in order. A downstream service can then store the last sequence
it handled for each resource and skip any event that isn't higher:

```python
if int(event["metadata"]["sequence"]) <= last_sequence[event["resource"]["id"]]:
    return  # already handled
```

Compare sequences as integers. They are strings in the JSON so that JavaScript
doesn't lose precision, and as strings `"99"` sorts after `"100"`.

## Recover from 410 Gone

Events are kept for 7 days by default. A consumer that has been stopped for
longer gets `410 Gone`, because events it hasn't read were removed. Resuming from
the oldest remaining event would hide the gap, so rebuild from the current state,
as `recover()` does:

1. Request `from=latest` and keep its `continue` token, without saving it yet.
2. List the resources you track and update your records. A resource you have that
   isn't listed was deleted.
3. Save the token, and resume from it.

Taking the position first means a change made while you list is still ahead of
you. Saving it last means a failure during the listing leaves the expired position in
place, so the consumer starts the recovery again.

You also get `410 Gone` when the position is newer than the newest event, which
happens after AuthProxy's database is restored from an older backup. Sequences
are then reused, so downstream services must also discard the last sequences they
stored. If new events have already passed the saved position, AuthProxy can't
tell, so resynchronize every consumer after a restore.

## Handle events

- **Read the resource for its current state.** An event says what changed, not
  the new value. By the time you read the resource, it may have changed again.
- **Expect `404`.** The resource may have been deleted, even if the event says
  `created`.
- **Ignore `changes` values you don't know.** New ones can be added.
- **Filter early.** `kind`, `changes`, `namespace`, `resourceId` and `actorId`
  are applied by AuthProxy, so the consumer receives only what it needs.

The [resource events reference](/reference/api/#resource-events) has the full
event format and parameters.
