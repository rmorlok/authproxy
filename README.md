# AuthProxy

AuthProxy is an open-source, white-labeled tool that helps you build 
integrations that you offer to your customers within your application. 

Building integrations is hard. You need to offer a portal to let your users connect 
3rd party system, go through the OAuth flow, refresh credentials, and handle cases 
where access gets revoked outside of your application. You need to respect 3rd 
party rate limits and backoff in a centralized way. You need to store all the 
data securely, and if you are building agents, you need to be able to restrict 
what an agent can do even within the context of specific customer.

AuthProxy is designed to solve these problems so that you can focus on the 
business logic of your application and providing value on top of those 
connections to 3rd parties.

![Two microservices send outbound API calls to AuthProxy, which applies rate limits through Redis and adds credentials before forwarding the calls to a third-party service.](docs/src/content/docs/images/authenticating-proxy.svg)

## What AuthProxy is and why use it

AuthProxy is a service that sits between your application's logic and the
third-party systems you let your customers connect to, centralizing the
management of credentials and rate limits. It centralizes OAuth tokens and API 
keys, injects credentials at request time, refreshes OAuth tokens, and records 
what happened.

![A user connects your application to Google Calendar and OneDrive with OAuth, and to Slack with an API key.](docs/src/content/docs/images/embedded-integrations.svg)

AuthProxy is useful when you want to:

- **Embed integrations into your product.** AuthProxy gives you the tools to
  offer integrations within your product in a way that looks like your product 
  without taking on all the complexity of building the marketplaces and connect 
  workflows yourself.
- **Avoid using SaaS providers for integration.** There are [many 
  solutions](https://docs.authproxy.net/reference/related-projects/)
  in the API integration space, most of which are SaaS providers. Becaues 
  AuthProxy is open-source, you can self-host the logic on your infrastructure 
  so 3rd Party credentials are in your control, while still getting the benefit 
  of best practices for how to manage integrations.
- **Build agentic systems that leverage data from 3rd parties.** When building 
  agents, you need to make sure that agent doesn't have direct access to 
  credentials for either internal systems or 3rd parties. AuthProxy provides 
  that secure control plane allowing you to issue short lived, scoped tokens to 
  your agent that controls what they can access.

AuthProxy focuses on authentication, connection lifecycle, proxying, 
providing tools to agents, and governance. It is not a workflow builder or a 
replacement for the business logic in your application. See the [core concepts](http://docs.authproxy.net/concepts/)
and [comparison with related projects](http://docs.authproxy.net/reference/related-projects/) for more detail.

## Demos

Start at the [AuthProxy demo](https://demo.authproxy.net/). The sign-in page is
a small stand-in for an application that embeds AuthProxy. Choose an example
identity, then open either the Marketplace or Admin UI.

[![2026-11-07.png](docs/screenshots/demo-home/2026-11-07.png)](https://demo.authproxy.net/)

The demo shell signs a short-lived, one-time JWT for the selected actor and
redirects the browser to AuthProxy. AuthProxy verifies the token and establishes
the UI session. In a real integration, your application performs this handoff
after authenticating its own user.

```mermaid
sequenceDiagram
    participant User
    participant Host as Host application
    participant UI as AuthProxy UI
    participant AP as AuthProxy

    User->>Host: Sign in and open integrations
    Host->>Host: Sign short-lived nonce JWT
    Host-->>UI: Redirect with authToken
    UI->>AP: Exchange token for session
    AP-->>UI: Session established
```

The demo is public and shared, so its contents may change or be reset. Do not
enter real credentials or private data.

### Connector Marketplace

![Create a connection in the AuthProxy Marketplace](docs/screenshots/marketplace-walkthrough/2026-11-07.gif)

The [Marketplace](https://marketplace.demo.authproxy.net/) shows how users
discover and manage integrations inside a host application. The demo catalog
includes:

- a no-auth connector;
- an API-key connector that accepts the intentionally fake key
  `demo-api-key`;
- a basic OAuth authorization-code flow;
- OAuth with tenant selection before authorization; and
- OAuth followed by resource selection after authorization.

The OAuth examples use a dedicated `go-oauth2-server` test provider instead of
a real third party. Use the credentials shown in the connector description, or
select **Register** on the provider login page to create any fake account you
want. This lets you test the complete connection flow without giving the demo
access to a real Google, GitHub, or other provider account.

### Administration and observability

![Manage AuthProxy through the Admin UI](docs/screenshots/admin-walkthrough/2026-11-07.gif)

The [Admin UI](https://admin.demo.authproxy.net/) lets operators inspect
namespaces, actors, connectors, connections, requests, tasks, encryption keys,
and rate limits.

[Grafana](https://demo.authproxy.net/grafana) is available with anonymous
viewer access. It includes an
[AuthProxy app-metrics dashboard](https://demo.authproxy.net/grafana/d/authproxy-app-metrics-demo/authproxy-app-metrics?orgId=1&from=now-1h&to=now)
and [Explore](https://demo.authproxy.net/grafana/explore?orgId=1), with
AuthProxy, Prometheus, Tempo, and Loki data sources.

## Developer quick start

You need [Git](https://git-scm.com/) and
[Docker Desktop](https://www.docker.com/products/docker-desktop/).

```bash
git clone https://github.com/rmorlok/authproxy.git
cd authproxy
docker compose --profile server up --build -d
```

The first run builds AuthProxy and its embedded UIs, then starts Postgres,
Redis, SeaweedFS, ClickHouse, and all four AuthProxy services. Verify the API:

```bash
curl http://localhost:8081/ping
```

The public and Admin services use a self-signed development certificate at
`https://localhost:8080` and `https://localhost:8082`; a browser will warn until
you trust it. Stop the stack with:

```bash
docker compose --profile server down
```

For local UI sign-in, source-mode development, alternate data stores, tests,
and observability, continue with the
[development quick start](http://docs.authproxy.net/development/quick-start/).

## License

This project is licensed under the MIT License - see the [LICENSE](LICENSE) file for details.

Built with ❤️ by [Ryan Morlok](https://github.com/rmorlok)
