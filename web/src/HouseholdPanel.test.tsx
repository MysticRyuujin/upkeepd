import { render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { HouseholdPanel } from "./HouseholdPanel";
import { api, type Capabilities, type Membership, type User } from "./api";

const owner: User = {
  id: "u1",
  email: "owner@example.com",
  display_name: "Owner",
  is_admin: false,
  email_verified: true,
  avatar_updated_at: null,
};

const capabilities: Capabilities = {
  mail: true,
  passkeys: true,
  sso: false,
  caldav_private: false,
};

const asOwner: Membership[] = [
  {
    household_id: "h1",
    name: "Maple Street",
    role: "owner",
    timezone: "UTC",
    unit_system: "metric",
  },
];

const asAdmin: Membership[] = [{ ...asOwner[0]!, role: "admin" }];

function stubLoad(members: { user: User; role: string }[]) {
  vi.spyOn(api, "household").mockResolvedValue({
    id: "h1",
    name: "Maple Street",
    timezone: "UTC",
    unit_system: "metric",
    locale: "en-US",
    week_start: 1,
    roll_overdue_events: false,
  });
  vi.spyOn(api, "members").mockResolvedValue(members as never);
}

function panel(households: Membership[]) {
  return (
    <HouseholdPanel
      householdID="h1"
      households={households}
      currentUser={owner}
      capabilities={capabilities}
      onChanged={() => {}}
    />
  );
}

describe("deleting a household", () => {
  beforeEach(() => {
    vi.restoreAllMocks();
  });

  it("is not offered to an admin who is not the owner", async () => {
    stubLoad([{ user: owner, role: "admin" }]);
    render(panel(asAdmin));

    await screen.findByText("Maple Street");
    expect(
      screen.queryByRole("button", { name: "Delete household" }),
    ).not.toBeInTheDocument();
  });

  it("stays disabled until the name is typed exactly", async () => {
    stubLoad([{ user: owner, role: "owner" }]);
    const impact = vi.spyOn(api, "householdDeleteImpact").mockResolvedValue({
      assets: 3,
      tasks: 7,
      readings: 2,
      attachments: 1,
      members: 1,
    });
    const remove = vi
      .spyOn(api, "deleteHousehold")
      .mockResolvedValue(undefined);

    render(panel(asOwner));
    await screen.findByText("Maple Street");

    await userEvent.click(
      screen.getByRole("button", { name: "Delete household" }),
    );
    await waitFor(() => expect(impact).toHaveBeenCalledWith("h1"));

    // The counts are stated before anything is typed.
    await screen.findByText(/3 assets, 7 tasks, 2 meter readings, 1 file/);

    const confirm = screen.getByRole("button", { name: "Delete permanently" });
    expect(confirm).toBeDisabled();

    const field = screen.getByLabelText('Type "Maple Street" to confirm');
    await userEvent.type(field, "maple street");
    expect(confirm).toBeDisabled();

    await userEvent.clear(field);
    await userEvent.type(field, "Maple Street");
    expect(confirm).toBeEnabled();

    await userEvent.click(confirm);
    await waitFor(() =>
      expect(remove).toHaveBeenCalledWith("h1", "Maple Street"),
    );
  });

  it("sends you to remove the others before asking for a name", async () => {
    const other: User = { ...owner, id: "u2", display_name: "Other" };
    stubLoad([
      { user: owner, role: "owner" },
      { user: other, role: "member" },
    ]);
    const remove = vi.spyOn(api, "deleteHousehold");
    vi.spyOn(api, "householdDeleteImpact").mockResolvedValue({
      assets: 0,
      tasks: 0,
      readings: 0,
      attachments: 0,
      members: 2,
    });

    render(panel(asOwner));
    await screen.findByText("Maple Street");

    await userEvent.click(
      screen.getByRole("button", { name: "Delete household" }),
    );

    await screen.findByText("Remove the others first");
    expect(
      screen.queryByLabelText('Type "Maple Street" to confirm'),
    ).not.toBeInTheDocument();
    expect(remove).not.toHaveBeenCalled();
  });
});

describe("moving overdue chores to today", () => {
  beforeEach(() => {
    vi.restoreAllMocks();
  });

  it("saves the setting with the rest of the household", async () => {
    stubLoad([{ user: owner, role: "owner" }]);
    const update = vi.spyOn(api, "updateHousehold").mockResolvedValue({
      id: "h1",
      name: "Maple Street",
      timezone: "UTC",
      unit_system: "metric",
      locale: "en-US",
      week_start: 1,
      roll_overdue_events: true,
    });

    render(panel(asOwner));
    expect(
      await screen.findByText("Stay on their due date"),
    ).toBeInTheDocument();

    await userEvent.click(screen.getByRole("button", { name: "Edit" }));
    await userEvent.click(
      screen.getByLabelText("Move overdue chores to today in calendars"),
    );
    await userEvent.click(screen.getByRole("button", { name: "Save" }));

    await waitFor(() =>
      expect(update).toHaveBeenCalledWith(
        "h1",
        expect.objectContaining({ roll_overdue_events: true }),
      ),
    );
  });
});
