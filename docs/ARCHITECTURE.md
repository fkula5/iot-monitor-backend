# IoT Monitor — Architecture & Domain Guide

This document explains **what the system does, how it is built and why**. It is the
entry point for new contributors. The [README](../README.md) covers setup and the
REST API reference.

- [1. What the system is](#1-what-the-system-is)
- [2. System context](#2-system-context)
- [3. Services at a glance](#3-services-at-a-glance)
- [4. Domain model](#4-domain-model)
- [5. Domain capabilities](#5-domain-capabilities)
- [6. Key flows](#6-key-flows)
- [7. Messaging topology](#7-messaging-topology)
- [8. Security model](#8-security-model)
- [9. Configuration reference](#9-configuration-reference)
- [10. Repository map](#10-repository-map)
- [11. Known constraints](#11-known-constraints)

---

## 1. What the system is

IoT Monitor lets a user **register sensors, watch their readings live, keep their
history, and get notified when a reading breaks a rule**. A web frontend
(Vue 3, separate repository `iot-monitor-fronted`) talks to this backend through
one HTTP/WebSocket entry point.

Every resource (sensor, group, alert rule, alert) belongs to exactly one user.
Sensor types are the only shared catalogue.

The backend is a set of Go microservices:

| Concern | How it is solved |
| --- | --- |
| Entry point | `api-gateway`: REST + WebSocket, JWT auth, rate limiting, CORS |
| Synchronous service calls | gRPC with Protocol Buffers (`proto/`) |
| Asynchronous events | RabbitMQ fanout exchanges |
| Relational data | PostgreSQL, one database per service, Ent ORM |
| Time series | TimescaleDB hypertable `sensor_readings` |
| Notifications | WebSocket push (gateway) and e-mail over SMTP (`alert-dispatcher`) |
| Test data | `data-generation-service` simulates readings for active sensors |

---

## 2. System context

```mermaid
flowchart LR
    User(["User (browser)"])
    FE["Frontend<br/>Vue 3 SPA"]
    NGINX["nginx<br/>TLS termination"]
    GW["api-gateway<br/>REST + WS"]

    subgraph Core["Core services (gRPC)"]
        AUTH["auth"]
        SENS["sensor-service"]
        DATA["data-processing"]
        ALRT["alert-service"]
    end

    subgraph Async["Event consumers"]
        DISP["alert-dispatcher"]
    end

    GEN["data-generation-service<br/>(simulator)"]
    MQ[["RabbitMQ"]]
    PG[("PostgreSQL + TimescaleDB<br/>iot_auth · iot_sensors · iot_data · iot_alerts")]
    SMTP[("SMTP server")]

    User --> FE -->|HTTPS / WSS| NGINX --> GW
    GW -->|gRPC| AUTH & SENS & DATA & ALRT
    GEN -->|gRPC ListSensors / GetSensor| SENS
    GEN -->|gRPC StoreReading| DATA
    DATA -->|gRPC GetSensor| SENS
    DATA -->|readings_exchange| MQ
    MQ -->|alert_engine_queue| ALRT
    ALRT -->|alerts_exchange| MQ
    MQ -->|alert_dispatcher_queue| DISP
    MQ -->|alerts queue| GW
    DISP -->|gRPC GetUser| AUTH
    DISP --> SMTP
    AUTH --> SMTP
    AUTH & SENS & DATA & ALRT --- PG
```

---

## 3. Services at a glance

| Service | Path | Exposes | Owns data | Calls | Consumes / publishes |
| --- | --- | --- | --- | --- | --- |
| **api-gateway** | `services/api-gateway` | HTTP `:API_GATEWAY_PORT` (REST, WS, Swagger, `/health`) | — (stateless, except open WS connections) | auth, sensor, data, alert (gRPC) | consumes `alerts` queue |
| **auth** | `services/auth` | gRPC `:50051` `AuthService` | `iot_auth.users` | SMTP (reset mail) | — |
| **sensor-service** | `services/sensor-service` | gRPC `:50052` `SensorService` | `iot_sensors`: sensors, sensor types, groups | — | — |
| **data-processing** | `services/data-processing` | gRPC `:50053` `DataService` (incl. server stream) | `iot_data.sensor_readings` (hypertable) | sensor (gRPC) | publishes `readings_exchange` |
| **alert-service** | `services/alert-service` | gRPC `:50054` `AlertService` | `iot_alerts`: alert rules, alerts | — | consumes `alert_engine_queue`, publishes `alerts_exchange` |
| **alert-dispatcher** | `services/alert-dispatcher` | — | — (in-memory cooldown cache) | auth (gRPC) | consumes `alert_dispatcher_queue` |
| **data-generation-service** | `services/data-generation-service` | — | — | sensor, data (gRPC) | — |

Shared code:

- `internal/auth`: JWT signing/validation and bcrypt password hashing, used by the
  gateway and auth.
- `internal/types`: HTTP DTOs and proto-to-JSON mappers used by the gateway.
- `internal/database`: Ent/PostgreSQL client setup.
- `pkg/logger`: zap logger with gRPC interceptors.
- `pkg/validator`: struct validation for request DTOs.

---

## 4. Domain model

The system has **five bounded contexts**. Each one is owned by one service and
stored in its own database. References across databases (`user_id`, `sensor_id`)
are plain IDs, not foreign keys, so consistency across services is kept by
application code.

```mermaid
erDiagram
    USER ||--o{ SENSOR : "owns (user_id)"
    USER ||--o{ SENSOR_GROUP : "owns (user_id)"
    USER ||--o{ ALERT_RULE : "owns (user_id)"
    USER ||--o{ ALERT : "receives (user_id)"
    SENSOR_TYPE ||--o{ SENSOR : "classifies"
    SENSOR_GROUP }o--o{ SENSOR : "groups"
    SENSOR ||--o{ READING : "produces (sensor_id)"
    SENSOR ||--o{ ALERT_RULE : "watched by (sensor_id)"
    ALERT_RULE ||--o{ ALERT : "raises"

    USER {
        int id PK
        string email UK
        string username UK
        string password_hash
        string first_name
        string last_name
        bool active
        string reset_token
        time reset_token_expires
    }
    SENSOR_TYPE {
        int id PK
        string name UK
        string model
        string manufacturer
        string unit
        float min_value
        float max_value
    }
    SENSOR {
        int id PK
        string name
        string location
        string description
        bool active
        int user_id
        int sensor_type_id FK
        time last_updated
    }
    SENSOR_GROUP {
        int id PK
        string name
        string description
        string color
        string icon
        int user_id
    }
    READING {
        timestamptz time
        bigint sensor_id
        double value
    }
    ALERT_RULE {
        int id PK
        string name
        int user_id
        int sensor_id
        string condition_type
        float threshold
        bool is_enabled
        bool is_triggered
    }
    ALERT {
        int id PK
        int rule_id FK
        int user_id
        float value
        string message
        bool is_read
        time triggered_at
    }
```

| Bounded context | Service / DB | Aggregates | Notes |
| --- | --- | --- | --- |
| **Identity** | auth / `iot_auth` | User | JWT issued here; `refresh_token*` columns exist but are not used yet |
| **Sensor catalogue** | sensor-service / `iot_sensors` | SensorType, Sensor, SensorGroup | SensorType is global; Sensor and SensorGroup are per user. Groups and sensors are many-to-many |
| **Telemetry** | data-processing / `iot_data` | Reading (time series) | Raw SQL on a TimescaleDB hypertable, index `(sensor_id, time DESC)` |
| **Alerting** | alert-service / `iot_alerts` | AlertRule → Alert | A rule keeps `is_triggered` state, so alerts fire only on state changes |
| **Notification** | alert-dispatcher, gateway | — | Stateless consumers of alert events |

---

## 5. Domain capabilities

### Identity (auth)
- **Register / login**: bcrypt password hashing (`BCRYPT_COST`); JWT returned with
  `expires_at` (`JWT_EXPIRATION_HOURS`, default 24h).
- **Profile**: read and update first and last name.
- **Password reset**: `ForgotPassword` always answers the same way, so it does not
  reveal whether an e-mail is registered. It stores a reset token with an expiry and
  e-mails a link `FRONTEND_URL/reset-password?token=…`. `ResetPassword` checks the
  token and expiry, then sets the new password, which must not be empty.

### Sensor catalogue (sensor-service)
- **Sensor types**: global CRUD; unit and expected `min_value`/`max_value` range,
  which the UI uses to flag out-of-range readings. Types have no owner, so any
  authenticated user can edit or delete any type.
- **Sensors**: per-user CRUD with a required type. `PUT /api/sensors/{id}/active`
  can only activate a sensor; to deactivate it, use `PUT /api/sensors/{id}` with
  `active: false`. Every call checks ownership (`user_id`). Internal callers
  (data-processing, generator) set `Internal: true` on `GetSensor` to skip the
  ownership check.
- **Sensor groups**: per-user named groups with color and icon; add and remove
  sensors; deleting a group keeps its sensors.

### Telemetry (data-processing)
- **Store reading** (`StoreReading`): it writes the reading to the hypertable,
  enriches it with the sensor name, location and unit, then:
  1. pushes it to live subscribers through an in-process pub/sub, and
  2. publishes it to `readings_exchange` for alert evaluation.
- **Query**: time range (`QueryReadings`, default last 24h in the gateway), latest
  N for one sensor (max 1000), latest reading for many sensors (batch).
- **Live stream** (`StreamReadings`): a gRPC server stream that first sends the latest
  value of each requested sensor, then every new reading.

### Alerting (alert-service)
- **Rules**: per sensor, `condition_type` ∈ `GT, LT, GTE, LTE, EQ, NEQ` with a
  `threshold`; they can be enabled or disabled. The gateway checks that the sensor
  belongs to the caller before creating or updating a rule.
- **Evaluation**: for every reading event, each enabled rule of that sensor is
  evaluated. Each rule is a two-state machine:

  ```mermaid
  stateDiagram-v2
      [*] --> Normal
      Normal --> Triggered: reading breaches rule\n→ save Alert, publish is_resolved=false
      Triggered --> Normal: reading back within rule\n→ publish is_resolved=true
      Triggered --> Triggered: still breaching\n(no new alert)
      Normal --> Normal: within rule
  ```

  The state change is a conditional `UPDATE … WHERE is_triggered = <old>`, so if
  several consumers process the same event, only one of them raises the alert.
- **Alerts**: paginated listing per user and mark as read.

### Notification
- **WebSocket push** (gateway): each alert event goes only to the WebSocket
  connections of `user_id`. The message `type` is `alert` or `alert_resolved`.
- **E-mail** (alert-dispatcher): looks up the user's e-mail through `auth.GetUser`
  and sends an HTML mail. A per-rule cooldown (`ALERT_COOLDOWN_DURATION`, default
  15m) prevents mail storms.

---

## 6. Key flows

### 6.1 Reading ingestion → live chart → alert

```mermaid
sequenceDiagram
    autonumber
    participant GEN as data-generation / client
    participant DATA as data-processing
    participant SENS as sensor-service
    participant TS as TimescaleDB
    participant MQ as RabbitMQ
    participant ALRT as alert-service
    participant GW as api-gateway
    participant UI as Browser (WS)
    participant DISP as alert-dispatcher

    GEN->>DATA: StoreReading(sensor_id, value, ts)
    DATA->>TS: INSERT sensor_readings
    DATA->>SENS: GetSensor(id, Internal)
    DATA-->>GW: StreamReadings update (in-process pub/sub → gRPC stream)
    GW-->>UI: {sensor_id, value, timestamp, sensor_name, unit}
    DATA->>MQ: publish readings_exchange
    MQ->>ALRT: alert_engine_queue
    ALRT->>ALRT: evaluate enabled rules, flip is_triggered
    ALRT->>MQ: publish alerts_exchange {user_id, rule_id, is_resolved, ...}
    MQ->>GW: alerts queue
    GW-->>UI: {type: "alert" | "alert_resolved", payload}
    MQ->>DISP: alert_dispatcher_queue
    DISP->>DISP: cooldown check
    DISP-->>DISP: GetUser via auth, send SMTP mail
```

### 6.2 Authenticated request and WebSocket handshake

```mermaid
sequenceDiagram
    participant UI as Browser
    participant GW as api-gateway
    participant AUTH as auth
    participant SVC as sensor / alert / data

    UI->>GW: POST /auth/login {email, password}
    GW->>AUTH: Login
    AUTH-->>GW: token, expires_at, user
    GW-->>UI: {"data": {token, expires_at, user}}
    UI->>GW: GET /api/sensors (Authorization: Bearer <jwt>)
    GW->>GW: JWT middleware → claims.user_id in context
    GW->>SVC: ListSensors(user_id)
    SVC-->>GW: sensors
    GW-->>UI: {"data": [...]}
    UI->>GW: WS /api/data/ws/readings?sensor_ids=1,2&token=<jwt>
    GW->>GW: validate token + Origin, filter sensor_ids to owned
    GW->>SVC: StreamReadings(owned ids) per subscription
```

The JWT is read from the `Authorization: Bearer` header, then from a `token` cookie,
and, **for WebSocket upgrades only**, from the `token` query parameter, which is
redacted in request logs. After connecting, a client can subscribe to more sensors
by sending `{"type": "subscribe", "sensor_ids": [..]}`.

### 6.3 Password reset

```mermaid
sequenceDiagram
    participant UI as Browser
    participant GW as api-gateway
    participant AUTH as auth
    participant MAIL as SMTP

    UI->>GW: POST /auth/forgot-password {email}
    GW->>AUTH: ForgotPassword
    AUTH->>MAIL: link FRONTEND_URL/reset-password?token=…
    AUTH-->>UI: same response whether or not the email exists
    UI->>GW: POST /auth/reset-password {token, new_password}
    GW->>AUTH: ResetPassword
    AUTH-->>UI: HTTP 200 {success, message}
```

Both endpoints return the raw `{success, message}` body without the `data` envelope.
An invalid or expired token is reported as **HTTP 200 with `success: false`**, so
clients must check `success`, not the status code.

---

## 7. Messaging topology

| Exchange (fanout, durable) | Publisher | Queue | Consumer |
| --- | --- | --- | --- |
| `readings_exchange` | data-processing | `alert_engine_queue` (durable) | alert-service |
| `alerts_exchange` | alert-service | `alert_dispatcher_queue` (durable) | alert-dispatcher |
| `alerts_exchange` | alert-service | `alerts` (durable) | api-gateway |

Message bodies (JSON):

```jsonc
// readings_exchange
{ "sensor_id": 1, "value": 23.4, "timestamp": "2026-12-09T10:00:00Z",
  "sensor_name": "Office", "location": "Room 1", "unit": "°C" }

// alerts_exchange
{ "alert_id": 42, "rule_id": 7, "user_id": 3, "sensor_id": 1,
  "message": "High temp Alert", "value": 31.2,
  "timestamp": "2026-12-09T10:00:00Z", "is_resolved": false }
```

All consumers use auto-ack. A message that fails to process is dropped, not
retried.

---

## 8. Security model

| Layer | Mechanism |
| --- | --- |
| Transport (edge) | nginx terminates TLS (`nginx/nginx.conf.template`), with a dedicated location for `/api/data/ws/` upgrades |
| Authentication | HS256 JWT signed with `JWT_SECRET`; gateway and auth refuse to start without it |
| Authorization | the gateway puts `user_id` from the token into every gRPC request; services filter by owner and return `NotFound` for resources of other users |
| Cross-service reads | `Internal: true` on `GetSensor` skips the owner check; only trusted internal callers should set it |
| Abuse protection | per-IP rate limits: global (`RATE_LIMIT_GLOBAL_*`) and stricter on `/auth/*` (`RATE_LIMIT_AUTH_*`) |
| Browser | CORS allow-list (`CORS_ALLOWED_ORIGINS`); the WebSocket `Origin` check uses the same list |
| Service-to-service | gRPC **without TLS or auth**. `docker-compose.yml` publishes the gRPC ports (50051–50054) and RabbitMQ on the host, so on a shared host they must be firewalled or unpublished |

---

## 9. Configuration reference

Variables read by the code, by service. `.env.example` is the template.

| Variable | Used by | Default / required |
| --- | --- | --- |
| `JWT_SECRET` | gateway, auth | **required** |
| `JWT_EXPIRATION_HOURS` | auth | 24 |
| `BCRYPT_COST` | auth | — |
| `FRONTEND_URL` | auth (reset link) | `http://localhost:5173` |
| `API_GATEWAY_PORT` | gateway | 8080 |
| `CORS_ALLOWED_ORIGINS` | gateway | `http://localhost:5173` |
| `RATE_LIMIT_GLOBAL_REQUESTS` / `_WINDOW` | gateway | 100 / 1m |
| `RATE_LIMIT_AUTH_REQUESTS` / `_WINDOW` | gateway | 5 / 1m |
| `AUTH_SERVICE_GRPC_ADDR` / `_PORT` | gateway, dispatcher / auth | `localhost:50051` |
| `SENSOR_SERVICE_GRPC_ADDR` / `_PORT` | gateway, data, generator / sensor | `localhost:50052` |
| `DATA_SERVICE_GRPC_ADDR` / `_PORT` | gateway, generator / data | `localhost:50053` |
| `ALERT_SERVICE_GRPC_ADDR` / `_PORT` | gateway / alert | `localhost:50054` |
| `DB_HOST`, `DB_PORT`, `POSTGRES_USER`, `POSTGRES_PASSWORD` | all DB services, `init-db.sh` | required |
| `<SERVICE>_DB_NAME` / `_DB_USER` / `_DB_PASSWORD` | auth, sensor, data, alert | required |
| `RABBITMQ_URL` | gateway, data, alert, dispatcher | `amqp://guest:guest@localhost:5672/` in gateway |
| `SMTP_HOST`, `SMTP_PORT`, `SMTP_USER`, `SMTP_PASS`, `SMTP_FROM` | auth, dispatcher | Mailtrap-style defaults |
| `ALERT_COOLDOWN_DURATION` | dispatcher | 15m |
| `LOG_LEVEL`, `ENVIRONMENT` | all (logger) | `info`; `production` switches to JSON logs |

---

## 10. Repository map

```
proto/                    gRPC contracts — the source of truth for service APIs
internal/proto/           generated Go code (make generate-proto)
internal/{auth,types,database}   shared code (JWT/bcrypt, HTTP DTOs, DB client)
pkg/{logger,validator}    reusable libraries
services/<name>/
  main.go                 wiring: config, DB, RabbitMQ, gRPC server
  handlers/               transport layer (gRPC or HTTP)
  service(s)/             business logic
  storage/                persistence (Ent or SQL)
  ent/schema/             Ent entity definitions (rest of ent/ is generated)
services/api-gateway/{routes,handlers,middleware,docs}   HTTP layer + Swagger
cmd/seeder/               seed data for local development
init-db.sh                creates per-service databases/users and the hypertable
docker-compose.yml        full local stack; nginx/ for TLS reverse proxy
```

Each service follows a **handler → service → storage** layering. A new feature
usually needs changes in: `proto/*.proto` → `make generate-proto` → the service's
handler, service and storage → a gateway route and handler → `internal/types` DTOs →
Swagger (`swag init`).

---

## 11. Known constraints

Design limits to keep in mind when changing or scaling the system:

- **Live readings stay inside one data-processing process.** `StreamReadings`
  subscribers are an in-memory map, so with more than one data-processing replica a
  client only sees readings stored by the replica it is connected to.
- **The gateway holds state**: open WebSocket connections and one gRPC stream per
  subscription. Scaling it out needs sticky sessions or a shared broadcast channel.
  All gateway replicas consume the same `alerts` queue, so each alert event reaches
  only one replica.
- **At-most-once events**: auto-ack consumers, and there is no reconnect logic for
  RabbitMQ in the gateway or alert-service.
- **No referential integrity across services**: deleting a sensor does not delete its
  readings, alert rules or alerts.
- **Readings are `float32` in proto** but `double` in storage and rules. `EQ`/`NEQ`
  on fractional thresholds may never match.
- **No refresh tokens** yet: when a JWT expires, the user has to log in again.
- **Rate limits count by `RemoteAddr`.** `httprate.LimitByIP` runs before the
  `RealIP` middleware, so behind nginx all users share one bucket.
- **The simulator only covers users 1–7.** `data-generation-service` lists sensors
  for hard-coded user IDs 1–7 every minute, with one 5s timeout per cycle.
- **Not implemented yet:** login lockout (`MAX_LOGIN_ATTEMPTS`,
  `LOCKOUT_DURATION_MINUTES`), a configurable generation interval
  (`DATA_GENERATION_INTERVAL_SECONDS`), password change for a logged-in user, and an
  unread-alerts count.

Detailed reviews with recommendations (in Polish) were produced in December 2026:
architecture, code quality, and gaps/dead code. Ask the maintainer for them if they
are not in the repository.
