import { component$, useVisibleTask$ } from "@builder.io/qwik";
import type { DocumentHead, RequestHandler } from "@builder.io/qwik-city";
import { Nav } from "../components/nav/Nav";
import { LandingPage } from "../components/landing/LandingPage";
import { SEO_DOCS_MAP } from "../data/docs";
import { docHref } from "../data/docs-html";

const jsonLd = {
  "@context": "https://schema.org",
  "@graph": [
    {
      "@type": "WebSite",
      name: "Kaptanto",
      url: "https://kaptan.to/",
      inLanguage: "en",
    },
    {
      "@type": "Organization",
      name: "Kaptanto",
      url: "https://kaptan.to",
      logo: "https://kaptan.to/logo.png",
      sameAs: ["https://github.com/olucasandrade/kaptanto"],
    },
    {
      "@type": "SoftwareApplication",
      name: "Kaptanto",
      applicationCategory: "DeveloperApplication",
      operatingSystem: "Linux, macOS, Windows",
      description:
        "Universal change data capture for Postgres and MongoDB with real-time event streaming.",
      license: "https://opensource.org/licenses/Apache-2.0",
      downloadUrl: "https://get.kaptan.to",
      softwareVersion: "1.1.0",
    },
  ],
};

export const onGet: RequestHandler = ({ url, redirect }) => {
  const doc = url.searchParams.get("doc");
  if (doc && SEO_DOCS_MAP.has(doc)) throw redirect(301, docHref(doc));
};

export default component$(() => {
  // eslint-disable-next-line qwik/no-use-visible-task
  useVisibleTask$(() => {
    const obs = new IntersectionObserver(
      (entries) => {
        entries.forEach((entry) => {
          if (entry.isIntersecting) {
            entry.target.classList.add("v");
            obs.unobserve(entry.target);
          }
        });
      },
      { threshold: 0.06 },
    );
    document.querySelectorAll(".sr:not(.v)").forEach((el) => obs.observe(el));
    return () => obs.disconnect();
  });

  return (
    <>
      <Nav />
      <LandingPage />
    </>
  );
});

export const head: DocumentHead = {
  title: "PostgreSQL and MongoDB CDC | Kaptanto",
  meta: [
    { name: "author", content: "Kaptanto" },
    { name: "application-name", content: "Kaptanto" },
    { name: "theme-color", content: "#050505" },
    { name: "format-detection", content: "telephone=no" },
    {
      name: "description",
      content:
        "Open-source universal CDC for Postgres and MongoDB. Stream real-time database changes via stdout, SSE, gRPC, or push to NATS, SQS, Kafka, Pub/Sub, and RabbitMQ — one static binary for stream outputs, ready to connect to your existing brokers.",
    },
    {
      name: "robots",
      content: "index,follow,max-image-preview:large,max-snippet:-1",
    },
    {
      name: "keywords",
      content:
        "change data capture, cdc postgres, cdc mongodb, realtime database events, open source cdc, wal logical replication, kafka cdc, sqs cdc, nats cdc, pubsub cdc, rabbitmq cdc, queue sink",
    },
    { property: "og:type", content: "website" },
    { property: "og:locale", content: "en_US" },
    { property: "og:site_name", content: "Kaptanto" },
    { property: "og:title", content: "PostgreSQL and MongoDB CDC | Kaptanto" },
    {
      property: "og:description",
      content:
        "Stream every insert, update, and delete from Postgres and MongoDB with one binary.",
    },
    { property: "og:url", content: "https://kaptan.to/" },
    { property: "og:image", content: "https://kaptan.to/og-image.png" },
    { property: "og:image:alt", content: "Kaptanto — universal database CDC" },
    { property: "og:image:width", content: "1200" },
    { property: "og:image:height", content: "630" },
    { property: "og:image:type", content: "image/png" },
    { name: "twitter:card", content: "summary_large_image" },
    { name: "twitter:site", content: "@kaptanto" },
    { name: "twitter:title", content: "PostgreSQL and MongoDB CDC | Kaptanto" },
    {
      name: "twitter:description",
      content:
        "Open-source CDC with ten outputs (stdout, SSE, gRPC, webhook, vector, NATS, SQS, Kafka, Pub/Sub, RabbitMQ) plus optional MCP and actions.",
    },
    { name: "twitter:image", content: "https://kaptan.to/og-image.png" },
  ],
  links: [
    { rel: "preconnect", href: "https://fonts.googleapis.com" },
    {
      rel: "preconnect",
      href: "https://fonts.gstatic.com",
      crossorigin: "anonymous",
    },
    {
      rel: "stylesheet",
      href: "https://fonts.googleapis.com/css2?family=IBM+Plex+Mono:wght@400;500;600;700&family=IBM+Plex+Sans:wght@300;400;500;600;700&display=swap",
    },
    { rel: "stylesheet", href: "/legacy.css" },
    { rel: "stylesheet", href: "/ui-fixes.css" },
    { rel: "icon", type: "image/png", href: "/logo.png" },
    { rel: "alternate", hreflang: "en", href: "https://kaptan.to/" },
    { rel: "alternate", hreflang: "x-default", href: "https://kaptan.to/" },
    { rel: "sitemap", type: "application/xml", href: "/sitemap.xml" },
  ],
  scripts: [
    {
      props: { type: "application/ld+json" },
      script: JSON.stringify(jsonLd),
    },
  ],
};
