import { render, screen } from "@testing-library/react";
import { describe, expect, it } from "vitest";
import { LinkifiedText } from "./ui";

describe("LinkifiedText", () => {
  it("makes web URLs clickable without including sentence punctuation", () => {
    render(
      <p>
        <LinkifiedText text="Manual: https://example.com/manual.pdf. Backup: http://example.net/copy" />
      </p>,
    );

    expect(
      screen.getByRole("link", { name: "https://example.com/manual.pdf" }),
    ).toHaveAttribute("href", "https://example.com/manual.pdf");
    expect(
      screen.getByRole("link", { name: "http://example.net/copy" }),
    ).toHaveAttribute("href", "http://example.net/copy");
    expect(screen.getByText(". Backup:", { exact: false })).toBeInTheDocument();
  });
});
