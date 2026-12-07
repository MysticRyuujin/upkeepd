import { render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { AssetDetail } from "./AssetDetail";
import {
  api,
  type AssetDetail as AssetDetailData,
  type Attachment,
} from "./api";

vi.mock("./api", () => {
  class ApiError extends Error {}
  return {
    ApiError,
    messageOf: (err: unknown, fallback: string) =>
      err instanceof ApiError ? err.message : fallback,
    api: {
      asset: vi.fn(),
      assets: vi.fn(),
      assetTypes: vi.fn(),
      updateAsset: vi.fn(),
      assetTypeCatalog: vi.fn(),
      installAssetTypeCatalogEntry: vi.fn(),
      attachmentURL: vi.fn(
        (_householdID: string, id: string) => `/files/${id}`,
      ),
      updateAttachment: vi.fn(),
      deleteAttachment: vi.fn(),
    },
  };
});

const mocked = vi.mocked(api);

const link: Attachment = {
  id: "link-1",
  asset_id: "asset-1",
  task_id: null,
  filename: null,
  content_type: null,
  byte_size: null,
  checksum: null,
  link_url: "https://example.com/old",
  is_link: true,
  title: "Warranty",
  note: "Old copy",
  created_at: "2026-09-03T12:00:00Z",
};

const photo: Attachment = {
  id: "photo-1",
  asset_id: "asset-1",
  task_id: null,
  filename: "model.jpg",
  content_type: "image/jpeg",
  byte_size: 100,
  checksum: "abc",
  link_url: null,
  is_link: false,
  title: "Model plate",
  note: "See https://example.com/model",
  created_at: "2026-09-03T12:00:00Z",
};

const detail: AssetDetailData = {
  asset: {
    id: "asset-1",
    name: "Furnace",
    notes: "Manual at https://example.com/furnace",
    asset_type_id: "type-1",
    parent_id: null,
    attributes: {},
    archived: false,
  },
  asset_type: {
    id: "type-1",
    name: "Appliance",
    fields: [],
    catalog_slug: null,
    catalog_revision: null,
    catalog_update_available: false,
  },
  missing_details: null,
  ancestors: [],
  children: [],
  meters: [],
  latest_readings: {},
  attachments: [photo, link],
  tasks: [],
  delete_impact: {
    children: 0,
    tasks: 0,
    meters: 0,
    readings: 0,
    attachments: 2,
  },
};

beforeEach(() => {
  vi.clearAllMocks();
  mocked.asset.mockResolvedValue(detail);
  mocked.assets.mockResolvedValue([detail.asset]);
  mocked.assetTypes.mockResolvedValue([detail.asset_type]);
  mocked.updateAttachment.mockResolvedValue(link);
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

describe("asset attachments", () => {
  it("edits a link URL, name, and note", async () => {
    const user = userEvent.setup();
    render(
      <AssetDetail
        householdID="household-1"
        assetID="asset-1"
        canManage={false}
        onBack={() => {}}
        onOpenAsset={() => {}}
        onOpenTask={() => {}}
      />,
    );

    const warranty = await screen.findByRole("link", { name: "Warranty" });
    const card = warranty.closest("div");
    expect(card).not.toBeNull();
    await user.click(within(card!).getByRole("button", { name: "Edit" }));

    expect(
      screen.getByRole("dialog", { name: "Edit this link" }),
    ).toBeInTheDocument();
    await user.clear(screen.getByLabelText("Link"));
    await user.type(screen.getByLabelText("Link"), "https://example.com/new");
    await user.clear(screen.getByLabelText(/^Name/));
    await user.type(screen.getByLabelText(/^Name/), "New warranty");
    await user.clear(screen.getByLabelText(/^Note/));
    await user.type(screen.getByLabelText(/^Note/), "Current copy");
    await user.click(screen.getByRole("button", { name: "Save" }));

    expect(mocked.updateAttachment).toHaveBeenCalledWith(
      "household-1",
      "link-1",
      {
        title: "New warranty",
        note: "Current copy",
        url: "https://example.com/new",
      },
    );
  });

  it("labels photo actions as Edit and links URLs in notes", async () => {
    const user = userEvent.setup();
    render(
      <AssetDetail
        householdID="household-1"
        assetID="asset-1"
        canManage={false}
        onBack={() => {}}
        onOpenAsset={() => {}}
        onOpenTask={() => {}}
      />,
    );

    const image = await screen.findByRole("img", { name: "Model plate" });
    const item = image.closest("li");
    expect(item).not.toBeNull();
    expect(
      within(item!).queryByRole("button", { name: "Rename" }),
    ).not.toBeInTheDocument();
    await user.click(within(item!).getByRole("button", { name: "Edit" }));

    expect(
      screen.getByRole("dialog", { name: "Edit this photo" }),
    ).toBeInTheDocument();
    expect(screen.getByLabelText(/^Note/)).toHaveValue(
      "See https://example.com/model",
    );
    expect(
      screen.getByRole("link", { name: "https://example.com/furnace" }),
    ).toBeInTheDocument();
  });
});

describe("asset editing", () => {
  it("round-trips former values on save", async () => {
    const user = userEvent.setup();
    const withFormer = {
      ...detail,
      asset: {
        ...detail.asset,
        attributes: { old_code: "A-19" },
      },
    };
    mocked.asset.mockResolvedValue(withFormer);
    mocked.updateAsset.mockResolvedValue(withFormer.asset);

    render(
      <AssetDetail
        householdID="household-1"
        assetID="asset-1"
        canManage={false}
        onBack={() => {}}
        onOpenAsset={() => {}}
        onOpenTask={() => {}}
      />,
    );

    const edit = (await screen.findAllByRole("button", { name: "Edit" }))[0];
    await user.click(edit!);
    expect(screen.getByText("Former details (1)")).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Save" }));

    expect(mocked.updateAsset).toHaveBeenCalledWith(
      "household-1",
      "asset-1",
      expect.objectContaining({ attributes: { old_code: "A-19" } }),
    );
  });

  it("keeps shared and former values when the type changes", async () => {
    const user = userEvent.setup();
    const appliance = {
      ...detail.asset_type,
      fields: [
        { key: "brand", label: "Brand", type: "text" as const },
        { key: "filter_size", label: "Filter size", type: "text" as const },
      ],
    };
    const refrigerator = {
      ...detail.asset_type,
      id: "type-refrigerator",
      name: "Refrigerator",
      fields: [{ key: "brand", label: "Brand", type: "text" as const }],
    };
    const switching = {
      ...detail,
      asset: {
        ...detail.asset,
        attributes: { brand: "Acme", filter_size: "20x25x1 in" },
      },
      asset_type: appliance,
    };
    mocked.asset.mockResolvedValue(switching);
    mocked.assetTypes.mockResolvedValue([appliance, refrigerator]);
    mocked.updateAsset.mockResolvedValue(switching.asset);

    render(
      <AssetDetail
        householdID="household-1"
        assetID="asset-1"
        canManage={false}
        onBack={() => {}}
        onOpenAsset={() => {}}
        onOpenTask={() => {}}
      />,
    );

    await user.click(
      (await screen.findAllByRole("button", { name: "Edit" }))[0]!,
    );
    await user.selectOptions(
      screen.getByLabelText("Asset type", { exact: false }),
      "type-refrigerator",
    );
    expect(screen.getByText("Former details (1)")).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Save" }));

    expect(mocked.updateAsset).toHaveBeenCalledWith(
      "household-1",
      "asset-1",
      expect.objectContaining({
        asset_type_id: "type-refrigerator",
        attributes: { brand: "Acme", filter_size: "20x25x1 in" },
      }),
    );
  });

  it("installs and selects a catalog type without clearing the edit draft", async () => {
    const user = userEvent.setup();
    const installed = {
      ...detail.asset_type,
      id: "type-refrigerator",
      name: "Refrigerator",
      fields: [{ key: "brand", label: "Brand", type: "text" as const }],
      catalog_slug: "appliance.refrigerator",
      catalog_revision: 1,
    };
    mocked.installAssetTypeCatalogEntry.mockResolvedValue(installed);

    render(
      <AssetDetail
        householdID="household-1"
        assetID="asset-1"
        canManage
        onBack={() => {}}
        onOpenAsset={() => {}}
        onOpenTask={() => {}}
      />,
    );

    await user.click(
      (await screen.findAllByRole("button", { name: "Edit" }))[0]!,
    );
    await user.clear(screen.getByLabelText("Name"));
    await user.type(screen.getByLabelText("Name"), "Basement furnace");
    await user.click(
      screen.getByRole("button", { name: "Add type from catalog" }),
    );
    await user.click(await screen.findByRole("button", { name: "Select" }));
    await user.click(screen.getByRole("button", { name: "Install" }));

    expect(screen.getByLabelText("Name")).toHaveValue("Basement furnace");
    expect(screen.getByLabelText("Asset type", { exact: false })).toHaveValue(
      "type-refrigerator",
    );
  });
});
