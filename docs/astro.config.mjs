import { defineConfig } from 'astro/config';
import starlight from '@astrojs/starlight';
import astroMermaid from 'astro-mermaid';

export default defineConfig({
  site: 'https://docs.authproxy.net',
  integrations: [
    astroMermaid({
      autoTheme: true,
      enableLog: false,
      mermaidConfig: {
        securityLevel: 'strict',
      },
    }),
    starlight({
      title: 'AuthProxy',
      description:
        'Create, secure, use, and operate third-party API connections from one integration platform.',
      customCss: ['./src/styles/custom.css'],
      lastUpdated: true,
      editLink: {
        baseUrl: 'https://github.com/rmorlok/authproxy/edit/main/docs/',
      },
      social: [
        {
          icon: 'github',
          label: 'GitHub',
          href: 'https://github.com/rmorlok/authproxy',
        },
      ],
      sidebar: [
        {
          label: 'Get started',
          items: [
            { label: 'Documentation home', link: '/' },
            'getting-started/demo',
            'development/quick-start',
          ],
        },
        {
          label: 'Concepts',
          items: [
            'concepts',
            'concepts/core-model',
            'concepts/labels-and-annotations',
          ],
        },
        {
          label: 'Integrate',
          items: [
            'integration',
            'integration/host-application',
            'integration/marketplace',
            'integration/resource-events',
            'integration/connector-setup-flow',
            'integration/connector-predicates',
          ],
        },
        {
          label: 'SDKs & API',
          items: [
            'sdks',
            'sdks/proxying',
            'sdks/javascript',
            'sdks/python',
            'development/cli',
            'reference/resources',
            'reference/api',
          ],
        },
        {
          label: 'Deploy',
          items: [
            'deployment',
            'deployment/helm',
            'deployment/kustomize',
            'deployment/container-images',
            'deployment/eks-runbook',
          ],
        },
        {
          label: 'Operate',
          items: [
            'operations',
            'operations/load-testing',
            'operations/telemetry',
            'operations/migrations',
            'operations/app-metrics',
            'operations/rate-limits',
            'operations/oauth2-token-refresh',
            'operations/background-tasks',
            'operations/connector-lifecycle',
            'operations/connector-generation-migrations',
            'operations/blob-storage',
            'operations/redis-insight',
          ],
        },
        {
          label: 'Security',
          items: [
            'security',
            'security/authentication-and-authorization',
            'security/permission-resources-and-verbs',
            'security/encryption',
          ],
        },
        {
          label: 'Develop',
          items: [
            'development',
            'development/local-development',
            'development/codebase',
            'development/workflows',
            {
              label: 'Design notes',
              collapsed: true,
              items: [
                'development/design',
                'development/design/bounded-javascript',
                'development/design/tools-and-toolsets',
                'development/design/kubernetes-resource-api',
                'development/design/key-model-migration',
                'development/design/oauth-provider-identity',
                'development/design/resource-change-events',
                'development/design/resource-event-api',
                'development/design/namespace-deletion',
              ],
            },
          ],
        },
        {
          label: 'Reference',
          collapsed: true,
          items: [
            'reference',
            'reference/configuration',
            'reference/related-projects',
          ],
        },
      ],
    }),
  ],
});
