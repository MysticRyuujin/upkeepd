import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { AssetTypes } from "./AssetTypes";
import { api, type AssetType, type AssetTypeCatalogEntry } from "./api";

vi.mock("./api", () => {
  class ApiError extends Error {}
  return {
    ApiError,
    messageOf: (err: unknown, fallback: string) =>
      err instanceof ApiError ? err.message : fallback,
    api: {
      assetTypeCatalog: vi.fn(),
      installAssetTypeCatalogEntry: vi.fn(),
      createAssetType: vi.fn(),
      updateAssetType: vi.fn(),
      deleteAssetType: vi.fn(),
      assetTypeCatalogUpdate: vi.fn(),
      applyAssetTypeCatalogUpdate: vi.fn(),
    },
  };
});

const mocked = vi.mocked(api);

const appliance: AssetType = {
  id: "type-appliance",
  name: "Appliance",
  fields: [{ key: "brand", label: "Brand", type: "text" }],
  catalog_slug: "appliance",
  catalog_revision: 1,
  catalog_update_available: false,
};

const refrigerator: AssetTypeCatalogEntry = {
  slug: "appliance.refrigerator",
  revision: 1,
  family: "Appliances",
  name: "Refrigerator",
  fields: [{ key: "brand", label: "Brand", type: "text" }],
  installed_asset_type_id: null,
  installed_revision: null,
};

beforeEach(() => {
  vi.clearAllMocks();
  mocked.assetTypeCatalog.mockResolvedValue([refrigerator]);
  mocked.installAssetTypeCatalogEntry.mockResolvedValue({
    ...appliance,
    id: "type-refrigerator",
    name: "Refrigerator",
    catalog_slug: refrigerator.slug,
  });
  mocked.createAssetType.mockResolvedValue(appliance);
});

describe("AssetTypes", () => {
  it("installs a searched catalog entry", async () => {
    const user = userEvent.setup();
    const onChanged = vi.fn().mockResolvedValue(undefined);
    render(
      <AssetTypes
        householdID="household-1"
        types={[appliance]}
        canManage
        onChanged={onChanged}
      />,
    );

    await user.click(screen.getByRole("button", { name: "Add from catalog" }));
    expect(
      await screen.findByRole("dialog", { name: "Add from catalog" }),
    ).toBeInTheDocument();
    await user.type(screen.getByLabelText("Search"), "refrig");
    await user.click(await screen.findByRole("button", { name: "Select" }));
    await user.click(screen.getByRole("button", { name: "Install" }));

    expect(mocked.installAssetTypeCatalogEntry).toHaveBeenCalledWith(
      "household-1",
      "appliance.refrigerator",
      undefined,
    );
    expect(onChanged).toHaveBeenCalled();
  });

  it("duplicates a catalog type as a custom type", async () => {
    const user = userEvent.setup();
    render(
      <AssetTypes
        householdID="household-1"
        types={[appliance]}
        canManage
        onChanged={vi.fn().mockResolvedValue(undefined)}
      />,
    );

    await user.click(screen.getByRole("button", { name: "Duplicate" }));
    expect(screen.getByLabelText("Name")).toHaveValue("Appliance copy");
    await user.click(screen.getByRole("button", { name: "Save type" }));

    expect(mocked.createAssetType).toHaveBeenCalledWith("household-1", {
      name: "Appliance copy",
      fields: [{ key: "brand", label: "Brand", type: "text" }],
    });
  });

  it("previews and applies a catalog update", async () => {
    const user = userEvent.setup();
    const old = { ...appliance, catalog_update_available: true };
    mocked.assetTypeCatalogUpdate.mockResolvedValue({
      available: true,
      installed_revision: 1,
      target_revision: 2,
      changes: [
        {
          kind: "added",
          key: "model_number",
          after: { key: "model_number", label: "Model number", type: "text" },
        },
      ],
      affected_asset_count: 0,
      former_value_count: 0,
      invalid_value_count: 0,
      counts_capped: false,
    });
    mocked.applyAssetTypeCatalogUpdate.mockResolvedValue({
      ...old,
      catalog_revision: 2,
      catalog_update_available: false,
    });

    render(
      <AssetTypes
        householdID="household-1"
        types={[old]}
        canManage
        onChanged={vi.fn().mockResolvedValue(undefined)}
      />,
    );

    await user.click(screen.getByRole("button", { name: "Review update" }));
    expect(await screen.findByText("Add Model number")).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Apply update" }));
    expect(mocked.applyAssetTypeCatalogUpdate).toHaveBeenCalledWith(
      "household-1",
      "type-appliance",
      2,
    );
  });

  it("hides catalog and type write actions from members", () => {
    render(
      <AssetTypes
        householdID="household-1"
        types={[appliance]}
        canManage={false}
        onChanged={vi.fn().mockResolvedValue(undefined)}
      />,
    );

    expect(
      screen.queryByRole("button", { name: "Add from catalog" }),
    ).not.toBeInTheDocument();
    expect(
      screen.queryByRole("button", { name: "New custom type" }),
    ).not.toBeInTheDocument();
    expect(
      screen.queryByRole("button", { name: "Edit" }),
    ).not.toBeInTheDocument();
    expect(
      screen.queryByRole("button", { name: "Duplicate" }),
    ).not.toBeInTheDocument();
    expect(
      screen.queryByRole("button", { name: "Delete" }),
    ).not.toBeInTheDocument();
  });

  it("derives a new field's key from its whole label", async () => {
    const user = userEvent.setup();
    render(
      <AssetTypes
        householdID="household-1"
        types={[appliance]}
        canManage
        onChanged={vi.fn().mockResolvedValue(undefined)}
      />,
    );

    await user.click(screen.getByRole("button", { name: "Duplicate" }));
    await user.click(screen.getByRole("button", { name: "Add a field" }));
    await user.type(screen.getAllByLabelText("Label")[1]!, "Oil type");
    await user.click(screen.getByRole("button", { name: "Save type" }));

    expect(mocked.createAssetType).toHaveBeenCalledWith("household-1", {
      name: "Appliance copy",
      fields: [
        { key: "brand", label: "Brand", type: "text" },
        { key: "oil_type", label: "Oil type", type: "text" },
      ],
    });
  });

  it("keeps a new key apart from current and removed keys", async () => {
    const user = userEvent.setup();
    const custom: AssetType = { ...appliance, catalog_slug: null };
    render(
      <AssetTypes
        householdID="household-1"
        types={[custom]}
        canManage
        onChanged={vi.fn().mockResolvedValue(undefined)}
      />,
    );

    await user.click(screen.getByRole("button", { name: "Edit" }));
    // Renaming a stored field leaves its key alone.
    await user.type(screen.getByLabelText("Label"), " name");
    await user.click(screen.getByRole("button", { name: "Remove" }));
    await user.click(screen.getByRole("button", { name: "Add a field" }));
    await user.type(screen.getByLabelText("Label"), "Brand");
    await user.click(screen.getByRole("button", { name: "Add a field" }));
    await user.type(screen.getAllByLabelText("Label")[1]!, "Brand");
    await user.click(screen.getByRole("button", { name: "Save type" }));

    expect(mocked.updateAssetType).toHaveBeenCalledWith(
      "household-1",
      "type-appliance",
      {
        name: "Appliance",
        fields: [
          { key: "brand_2", label: "Brand", type: "text" },
          { key: "brand_3", label: "Brand", type: "text" },
        ],
      },
    );
  });
});
