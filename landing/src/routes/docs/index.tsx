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

export const head: DocumentHead = {
  title: "Kaptanto Docs Index",
  meta: [
    {
      name: "description",
      content:
        "Configure Postgres or MongoDB change capture, choose an output, and check delivery guarantees.",
    },
  ],
};
