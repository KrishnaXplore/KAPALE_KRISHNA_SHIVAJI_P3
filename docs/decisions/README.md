# Architecture decision records

| ADR | Decision |
|---|---|
| [0001](0001-typed-composable-rules.md) | Promotions are a typed composable language, not code or fixed types |
| [0002](0002-claim-at-checkout.md) | Customer-limit claims are taken at checkout, not at quote time |
| [0003](0003-gateway-and-publish-linearization.md) | A version-stamping gateway, not a plain load balancer; the pointer swap is the linearization point |
| [0004](0004-exact-search-explicit-failure.md) | Exact branch-and-bound with explicit failure, never a silent heuristic |
| [0005](0005-single-tenant-and-availability.md) | Single tenant; single gateway and single Postgres primary accepted for this deployment |
| [0006](0006-trusted-catalog-prices.md) | Prices come from a versioned catalog, never from the client |
| [0007](0007-visit-is-committed-order.md) | A visit is one committed order |
| [0008](0008-tie-break-characteristic-vector.md) | Tie-break compares chosen rules as a vector in tie order |
| [0009](0009-production-solver.md) | Depth-first branch-and-bound with decomposition (search v3) is the production solver |
| [0010](0010-observability.md) | Hand-written Prometheus text format and signed `P3-Traceparent` header |
