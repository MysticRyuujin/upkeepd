import { useState } from "react";
import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { describe, expect, it, vi } from "vitest";
import { LinkifiedText, Modal } from "./ui";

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

describe("Modal", () => {
  function Typing() {
    const [text, setText] = useState("");
    // A new onClose on every render, as every caller passes.
    return (
      <Modal title="Rename" onClose={() => {}}>
        <input
          aria-label="Name"
          value={text}
          onChange={(e) => setText(e.target.value)}
        />
      </Modal>
    );
  }

  it("takes focus when it opens", () => {
    render(
      <Modal title="Plain" onClose={() => {}}>
        <p>Body</p>
      </Modal>,
    );
    expect(screen.getByRole("dialog", { name: "Plain" })).toHaveFocus();
  });

  it("leaves focus on an input that asked for it", () => {
    render(
      <Modal title="Rename" onClose={() => {}}>
        <input aria-label="Name" autoFocus />
      </Modal>,
    );
    expect(screen.getByLabelText("Name")).toHaveFocus();
  });

  it("does not take focus back while its content re-renders", async () => {
    render(<Typing />);
    const input = screen.getByLabelText("Name");
    await userEvent.click(input);
    await userEvent.keyboard("abc");
    expect(input).toHaveValue("abc");
    expect(input).toHaveFocus();
  });

  it("calls the latest onClose on Escape", async () => {
    const first = vi.fn();
    const second = vi.fn();
    const { rerender } = render(
      <Modal title="Plain" onClose={first}>
        <p>Body</p>
      </Modal>,
    );
    rerender(
      <Modal title="Plain" onClose={second}>
        <p>Body</p>
      </Modal>,
    );
    await userEvent.keyboard("{Escape}");
    expect(first).not.toHaveBeenCalled();
    expect(second).toHaveBeenCalledTimes(1);
  });

  it("closes only the top modal on Escape", async () => {
    const lower = vi.fn();
    const upper = vi.fn();
    render(
      <>
        <Modal title="Lower" onClose={lower}>
          <p>Body</p>
        </Modal>
        <Modal title="Upper" onClose={upper}>
          <p>Body</p>
        </Modal>
      </>,
    );
    await userEvent.keyboard("{Escape}");
    expect(upper).toHaveBeenCalledTimes(1);
    expect(lower).not.toHaveBeenCalled();
  });
});
