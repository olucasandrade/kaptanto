import { shareCardMeta } from "../../data/share-card";
import { component$ } from "@builder.io/qwik";
import type { DocumentHead } from "@builder.io/qwik-city";
import { SEO_DOCS } from "../../data/docs";

export default component$(() => {
  return (
    <main class="seo-docs">
      <div class="seo-wrap">
        <p class="seo-kicker">Kaptanto Documentation</p>
        <h1>Kaptanto documentation</h1>
        <p>
          Set up Postgres or MongoDB change capture, choose an output, and check
          delivery guarantees.
        </p>
        <ul>
          {SEO_DOCS.map((d) => (
            <li key={d.slug}>
              <a href={`/docs/${d.slug}/`}>{d.title}</a>
              <span>{d.description}</span>
            </li>
          ))}
        </ul>
      </div>
    </main>
  );
});

const title = "Kaptanto documentation";
const description =
  "Configure Postgres or MongoDB change capture, choose an output, and check delivery guarantees.";
const canonical = "https://kaptan.to/docs/";

export const head: DocumentHead = ({ url }) => ({
  title,
  meta: [
    { name: "description", content: description },
    { property: "og:type", content: "website" },
    { property: "og:title", content: title },
    { property: "og:description", content: description },
    { property: "og:url", content: canonical },
    { name: "twitter:title", content: title },
    { name: "twitter:description", content: description },
    ...shareCardMeta("docs", url),
  ],
  links: [{ rel: "canonical", href: canonical }],
});
