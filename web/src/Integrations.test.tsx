import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { Integrations } from "./Integrations";
import { api } from "./api";

describe("connecting a CalDAV server", () => {
  beforeEach(() => {
    vi.restoreAllMocks();
    vi.spyOn(api, "calendarAccounts").mockResolvedValue([]);
    vi.spyOn(api, "feeds").mockResolvedValue([]);
    vi.spyOn(api, "googleGuide").mockResolvedValue({
      redirect_uri: "",
      steps: [],
      notes: [],
      configured: false,
    } as never);
  });

  const privateNetwork = { name: "Allow a server on this private network" };

  it("offers a private network only where the instance allows one", async () => {
    const { unmount } = render(
      <Integrations householdID="h1" privateCalDAV={false} />,
    );
    await userEvent.click(await screen.findByRole("button", { name: "Connect" }));
    expect(screen.getByLabelText("Server URL")).toBeInTheDocument();
    expect(screen.queryByRole("checkbox", privateNetwork)).not.toBeInTheDocument();
    unmount();

    render(<Integrations householdID="h1" privateCalDAV />);
    await userEvent.click(await screen.findByRole("button", { name: "Connect" }));
    expect(screen.getByRole("checkbox", privateNetwork)).toBeInTheDocument();
  });
});
