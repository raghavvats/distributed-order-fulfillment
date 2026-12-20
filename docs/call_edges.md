# Service call edges

Every edge is synchronous HTTP/JSON unless noted. Service names match the
`service` label on metrics and logs and the `service.name` on traces.

| From        | To               | Calls                                                                 | Trigger |
|-------------|------------------|-----------------------------------------------------------------------|---------|
| gateway     | orders           | `POST /orders`, `GET /orders`, `GET /orders/{id}`, `POST /orders/{id}/cancel` | client request |
| gateway     | inventory        | `GET /products`, `GET /products/{sku}`                                | client request |
| orders      | inventory        | `POST /reservations`, `POST /reservations/{order_id}/commit`, `POST /reservations/{order_id}/release` | order saga, compensation, recovery sweeper |
| orders      | payments         | `POST /payments/authorize`, `POST /payments/{order_id}/void`          | order saga, compensation, recovery sweeper |
| orders      | fulfillment      | `POST /shipments`, `POST /shipments/{order_id}/cancel`                | order saga (after confirmation), cancellation, recovery sweeper |
| fulfillment | payments         | `POST /payments/{order_id}/capture`                                   | background shipping worker |
| fulfillment | orders           | `POST /orders/{id}/fulfilled`                                         | background notifier |
| payments    | payment-provider | `POST /v1/authorizations`, `POST /v1/authorizations/{id}/capture`, `POST /v1/authorizations/{id}/void` | authorize / capture / void |
| orders      | postgres         | schema `orders`                                                        | SQL (pgx) |
| inventory   | postgres         | schema `inventory`                                                     | SQL (pgx) |
| payments    | postgres         | schema `payments`                                                      | SQL (pgx) |
| fulfillment | postgres         | schema `fulfillment`                                                   | SQL (pgx) |

Plain edge list:

```
gateway -> orders
gateway -> inventory
orders -> inventory
orders -> payments
orders -> fulfillment
fulfillment -> payments
fulfillment -> orders
payments -> payment-provider
orders -> postgres
inventory -> postgres
payments -> postgres
fulfillment -> postgres
```

`payment-provider` is a stand-in for an external card processor. `traffic`
(the synthetic load generator) calls only `gateway`.

```mermaid
flowchart LR
  traffic --> gateway
  gateway --> orders
  gateway --> inventory
  orders --> inventory
  orders --> payments
  orders --> fulfillment
  fulfillment --> payments
  fulfillment --> orders
  payments --> provider[payment-provider]
  orders --> pg[(postgres)]
  inventory --> pg
  payments --> pg
  fulfillment --> pg
```

With the simulation overlay (`make sim-up`) the `payments -> postgres`,
`inventory -> postgres` and `payments -> payment-provider` edges pass through
Toxiproxy; the logical edges are unchanged.
