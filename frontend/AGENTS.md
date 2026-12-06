# Frontend Rules

Follow [core rules](../.agents/rules/core.md).

- Build contact-list URL state with `lib/contact-list-params.ts`.
- Follow existing components and design patterns. Prefer single-view forms; build a standalone design prototype only when the direction is uncertain.
- Preserve accessible roles and names. Avoid data-fetching waterfalls.
- In E2E tests, wait for the rendered consequence of an action, not for its network response. Use the Makefile E2E targets, which set up the environment.

Read the relevant entries in [frontend troubleshooting](../.agents/guides/frontend-troubleshooting.md) when changing URL state, forms, accessible menus, E2E selectors or isolation, or tour evidence.
