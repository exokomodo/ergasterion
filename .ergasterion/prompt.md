Follow repository conventions and keep ergasterion a single Go binary using only the Go 1.22 standard library (no third-party dependencies and no Go 1.23+ stdlib APIs).

- Write or update focused unit tests alongside the implementation.
- Preserve existing JSON fields and security guards on dashboard endpoints.
- Keep `dashboard.html` free of viewport-height CSS units (`vh`, `vb`, `vmax`) and render untrusted strings strictly with `textContent`.
