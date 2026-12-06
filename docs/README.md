# Documentation

| Guide | Use it for |
| --- | --- |
| [API](API.md) | Tokens, Swagger UI, API requests, and errors. |
| [LLM automation](LLM_GUIDE.md) | Domain context, workflows, examples, and MCP setup. |
| [OpenAPI contract](../api/openapi.yaml) | Exact endpoint and payload definitions. |
| [Architecture](ARCHITECTURE.md) | Current code boundaries, data model, and design constraints. |
| [Development](DEVELOPMENT.md) | Builds, tests, and local deployments. |
| [Operations](OPERATIONS.md) | Deployment, mail, SSO, health, backups, and restores. |
| [Known issues](KNOWN_ISSUES.md) | Open correctness findings and implementation limits. |

On a running instance, open `/docs` for interactive API documentation.
LLM clients can start at `/llms.txt` or read `/llms-full.txt`.
All URLs include the configured path prefix when one is present.

The API contract and LLM guide are shared with the running binary.
Update them with API changes. Completed implementation plans are not part of the maintained documentation.
