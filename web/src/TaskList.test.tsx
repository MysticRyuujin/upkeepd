import { render, screen } from "@testing-library/react";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { TaskList } from "./TaskList";
import { api } from "./api";

describe("TaskList", () => {
  beforeEach(() => {
    vi.restoreAllMocks();
    vi.spyOn(api, "taskCategories").mockResolvedValue([]);
    vi.spyOn(api, "assets").mockResolvedValue([]);
    vi.spyOn(api, "meters").mockResolvedValue([]);
  });

  it("shows the error when the first load fails", async () => {
    vi.spyOn(api, "tasks").mockRejectedValue(new Error("offline"));
    render(
      <TaskList
        householdID="h1"
        onOpenTask={vi.fn()}
        onManageCategories={vi.fn()}
      />,
    );

    expect(await screen.findByRole("alert")).toHaveTextContent(
      "Could not load tasks.",
    );
    expect(screen.queryByText("Loading tasks…")).not.toBeInTheDocument();
  });
});
