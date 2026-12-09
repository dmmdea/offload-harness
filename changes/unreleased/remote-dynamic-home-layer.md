### Preserve dynamic home-layer placement on remote composite dispatches

- **Remote dynamic multi-seat routing**: When a caller submits an unnamed contract (`layer: ""`) and remote placement selects a composite node's default home agent seat, the delegator no longer stamps `dispatched.Layer` onto the wire as an explicit layer pin, allowing the remote node to evaluate its own live occupancy (`warmFallback`, heavy utility conflicts, and live card leases) while keeping explicit layer requests, non-agent (`long`) routes, and non-home fallbacks pinned.
