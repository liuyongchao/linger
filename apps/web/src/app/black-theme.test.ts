// @vitest-environment jsdom
import { readFileSync } from "node:fs";
import { resolve } from "node:path";
import { afterEach, beforeEach, describe, expect, it } from "vitest";

// Only the local rules are needed; jsdom cannot load Tailwind's CSS import.
const appStyles = readFileSync(
  resolve(import.meta.dirname, "globals.css"),
  "utf8",
).replace(/^@import .*;$/gm, "");

// The shared test setup removes head nodes after each test.
beforeEach(() => {
  const stylesheet = document.createElement("style");
  stylesheet.textContent = appStyles;
  document.head.append(stylesheet);
});

afterEach(() => {
  delete document.documentElement.dataset.theme;
  document.body.replaceChildren();
});

describe("Black theme", () => {
  it("dims images in Messages and nothing else", () => {
    document.body.innerHTML = `
      <img class="chat-message-image" />
      <dialog class="app-dialog chat-image-viewer" open><img /></dialog>
      <span class="another-me-card-avatar"><img /></span>`;
    const filters = () =>
      Array.from(document.images, (image) => getComputedStyle(image).filter);

    expect(filters()).toEqual(["none", "none", "none"]);
    document.documentElement.dataset.theme = "dark";
    expect(filters()).toEqual(["brightness(0.9)", "none", "none"]);
  });

  it("fills the selected Agent card with the grey of any selected row", () => {
    document.body.innerHTML = `
      <div class="another-me-card" data-active="true" style="--am-brand: #97a593"></div>`;
    const card = document.querySelector(".another-me-card")!;

    expect(getComputedStyle(card).backgroundColor).toBe(
      "hsl(var(--town-sidebar-muted))",
    );
  });
});
