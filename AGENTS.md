# Project Scope

- Implement changes only in this catalog-proxy repository. Do not edit llama-swap or other upstream projects, unless specifically authorized.
- Upstream source available in the workspace is read-only reference material for verifying existing behavior.
- Use existing supported APIs as they are. Missing request identity, lifecycle timestamps, replay IDs, or
  other unavailable evidence must be represented as unsupported/unknown, not inferred or treated as an
  outstanding requirement to change upstream.
- Keep the README concise: project overview, essential development guidance, and links to user/operator
  documentation. Put detailed feature usage, CLI workflows, operational procedures, and evolving limits
  in the GitHub Wiki; update the relevant wiki page when behavior changes and link to it from the README
  when useful. Keep repository-specific implementation, testing, and contribution instructions here
  or in the README rather than duplicating them in the Wiki.
