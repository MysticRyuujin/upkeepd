import { cleanup } from "@testing-library/react";
import "@testing-library/jest-dom/vitest";
import { afterEach } from "vitest";

// testing-library only self-cleans when the runner provides globals; vitest
// does not by default, so unmount after every test and keep queries scoped
// to the current render.
afterEach(() => {
  cleanup();
});
