import SwaggerUI from "swagger-ui-dist/swagger-ui-bundle.js";
import "swagger-ui-dist/swagger-ui.css";
import "./api-docs.css";
import { docsRequest } from "./docs-request";
import {
  applyTheme,
  resolveTheme,
  saveTheme,
  storedTheme,
  watchSystemTheme,
  type Theme,
} from "./theme";

// The same preference the app uses, read from the same key: this page is a
// second entry point on one origin, not a separate site, so arriving here
// should not change the theme under somebody.
function paintTheme(theme: Theme): void {
  applyTheme(theme);
  // swagger-ui ships a dark theme of its own under a different class name, so
  // the preference has to be spelled both ways to reach it.
  document.documentElement.classList.toggle(
    "dark-mode",
    resolveTheme(theme) === "dark",
  );
  for (const b of document.querySelectorAll<HTMLButtonElement>(
    "#docs-theme button",
  )) {
    b.setAttribute("aria-pressed", String(b.dataset.theme === theme));
  }
}

paintTheme(storedTheme());
watchSystemTheme(() => paintTheme(storedTheme()));
document.getElementById("docs-theme")?.addEventListener("click", (e) => {
  const theme = (e.target as HTMLElement).closest("button")?.dataset.theme;
  if (theme === "light" || theme === "dark" || theme === "system") {
    saveTheme(theme);
    paintTheme(theme);
  }
});

SwaggerUI({
  dom_id: "#swagger-ui",
  url: new URL("./openapi.json", window.location.href).href,
  validatorUrl: null,
  persistAuthorization: false,
  withCredentials: false,
  queryConfigEnabled: false,
  deepLinking: true,
  filter: true,
  docExpansion: "none",
  requestInterceptor: docsRequest,
});
