import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { Assets } from "./Assets";
import { api, type AssetType } from "./api";

vi.mock("./api", () => {
  class ApiError extends Error {
    constructor(
      readonly status: number,
      readonly code: string,
      message: string,
      readonly field?: string,
    ) {
      super(message);
      this.name = "ApiError";
    }
  }
  return {
    ApiError,
    messageOf: (err: unknown, fallback: string) =>
      err instanceof ApiError ? err.message : fallback,
    api: {
      assets: vi.fn(),
      asset: vi.fn(),
      createAsset: vi.fn(),
      assetTypes: vi.fn(),
      assetTypeCatalog: vi.fn(),
      installAssetTypeCatalogEntry: vi.fn(),
    },
  };
});

const mocked = vi.mocked(api);

const general: AssetType = {
  id: "type-general",
  name: "General",
  fields: [],
  catalog_slug: "general",
  catalog_revision: 1,
  catalog_update_available: false,
};

const house: AssetType = {
  id: "type-house",
  name: "House",
  fields: [{ key: "year_built", label: "Year built", type: "number" }],
  catalog_slug: null,
  catalog_revision: null,
  catalog_update_available: false,
};

beforeEach(() => {
  vi.clearAllMocks();
  mocked.assets.mockResolvedValue([]);
  // The server returns General first, which is what the form preselects.
  mocked.assetTypes.mockResolvedValue([general, house]);
  mocked.assetTypeCatalog.mockResolvedValue([
    {
      slug: "appliance.refrigerator",
      revision: 1,
      family: "Appliances",
      name: "Refrigerator",
      fields: [{ key: "brand", label: "Brand", type: "text" }],
      installed_asset_type_id: null,
      installed_revision: null,
    },
  ]);
});

async function openNewAsset() {
  const user = userEvent.setup();
  render(
    <Assets
      householdID="h1"
      canManage={false}
      onOpenAsset={() => {}}
      onManageTypes={() => {}}
    />,
  );
  await user.click(await screen.findByRole("button", { name: "New asset" }));
  return user;
}

describe("NewAsset", () => {
  it("preselects General and shows the chosen type's details", async () => {
    const user = await openNewAsset();

    // General carries no fields, so nothing but the plain form shows.
    expect(screen.getByLabelText("Asset type", { exact: false })).toHaveValue(
      "type-general",
    );
    expect(screen.getByLabelText("Notes")).toBeInTheDocument();
    expect(screen.queryByText("House details")).not.toBeInTheDocument();

    await user.selectOptions(
      screen.getByLabelText("Asset type", { exact: false }),
      "type-house",
    );
    expect(await screen.findByText("House details")).toBeInTheDocument();
    expect(screen.getByLabelText("Year built")).toBeInTheDocument();
  });

  it("sends the asset type, notes, and attributes on create", async () => {
    const user = await openNewAsset();
    mocked.createAsset.mockResolvedValue({
      id: "a1",
      name: "Home",
      notes: null,
      asset_type_id: "type-house",
      parent_id: null,
      attributes: {},
      archived: false,
    });

    await user.type(screen.getByLabelText("Name"), "Home");
    await user.selectOptions(
      screen.getByLabelText("Asset type", { exact: false }),
      "type-house",
    );
    await user.type(screen.getByLabelText("Notes"), "Brick colonial.");
    await user.type(await screen.findByLabelText("Year built"), "1990");
    await user.click(screen.getByRole("button", { name: "Create" }));

    expect(mocked.createAsset).toHaveBeenCalledWith("h1", {
      name: "Home",
      notes: "Brick colonial.",
      asset_type_id: "type-house",
      parent_id: null,
      attributes: { year_built: 1990 },
    });
  });

  it("installs a type without clearing the asset draft", async () => {
    const user = userEvent.setup();
    const installed: AssetType = {
      id: "type-refrigerator",
      name: "Refrigerator",
      fields: [{ key: "brand", label: "Brand", type: "text" }],
      catalog_slug: "appliance.refrigerator",
      catalog_revision: 1,
      catalog_update_available: false,
    };
    mocked.installAssetTypeCatalogEntry.mockResolvedValue(installed);

    render(
      <Assets
        householdID="h1"
        canManage
        onOpenAsset={() => {}}
        onManageTypes={() => {}}
      />,
    );
    await user.click(await screen.findByRole("button", { name: "New asset" }));
    await user.type(screen.getByLabelText("Name"), "Kitchen fridge");
    await user.type(screen.getByLabelText("Notes"), "Bought locally");
    await user.click(
      screen.getByRole("button", { name: "Add type from catalog" }),
    );
    await user.click(await screen.findByRole("button", { name: "Select" }));
    await user.click(screen.getByRole("button", { name: "Install" }));

    expect(screen.getByLabelText("Name")).toHaveValue("Kitchen fridge");
    expect(screen.getByLabelText("Notes")).toHaveValue("Bought locally");
    expect(screen.getByLabelText("Asset type", { exact: false })).toHaveValue(
      "type-refrigerator",
    );
    expect(screen.getByText("Refrigerator details")).toBeInTheDocument();
  });

  it("shows the error when the first load fails", async () => {
    mocked.assets.mockRejectedValue(new Error("offline"));
    render(
      <Assets
        householdID="h1"
        canManage
        onOpenAsset={vi.fn()}
        onManageTypes={vi.fn()}
      />,
    );

    expect(await screen.findByRole("alert")).toHaveTextContent(
      "Could not load assets.",
    );
    expect(screen.queryByRole("status")).not.toBeInTheDocument();
  });
});
