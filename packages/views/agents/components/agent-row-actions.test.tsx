import { beforeEach, describe, expect, it, vi } from "vitest";
import { fireEvent, screen, waitFor } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import type { Agent } from "@multica/core/types";
import { renderWithI18n } from "../../test/i18n";

const mockIntentNavigate = vi.hoisted(() => vi.fn());
const mockDeleteAgent = vi.hoisted(() => vi.fn());

vi.mock("@multica/core/hooks", () => ({ useWorkspaceId: () => "ws-1" }));
vi.mock("@multica/core/paths", () => ({
  useWorkspacePaths: () => ({ agentDetail: (id: string) => `/acme/agents/${id}` }),
}));
vi.mock("@multica/core/api", () => ({ api: { deleteAgent: mockDeleteAgent } }));
vi.mock("../../navigation", () => ({
  AppLink: ({ href, children }: { href: string; children: React.ReactNode }) => (
    <a href={href}>{children}</a>
  ),
  useIntentNavigate: () => mockIntentNavigate,
}));

import { AgentRowActions } from "./agent-row-actions";

const agent = { id: "agent-1", name: "Lambda", archived_at: null } as Agent;
const archivedAgent = {
  id: "agent-2",
  name: "Old Grok",
  archived_at: "2026-12-27T12:00:00Z",
} as Agent;

function openMenu(target: Agent = agent, canManage = false) {
  renderWithI18n(
    <QueryClientProvider client={new QueryClient()}>
      <AgentRowActions
        agent={target}
        presence={null}
        canManage={canManage}
        duplicateHref="/acme/agents/new?duplicate=agent-1"
      />
    </QueryClientProvider>,
  );
  fireEvent.click(screen.getByRole("button", { name: "Row actions" }));
}

beforeEach(() => {
  vi.clearAllMocks();
  mockDeleteAgent.mockResolvedValue(undefined);
});

describe("AgentRowActions", () => {
  it("opens the agent's settings in place", () => {
    openMenu();
    fireEvent.click(screen.getByRole("menuitem", { name: "Settings" }));
    expect(mockIntentNavigate).toHaveBeenCalledWith(
      "/acme/agents/agent-1?view=general",
      "push",
    );
  });

  it("offers restore and delete for an archived agent", () => {
    openMenu(archivedAgent, true);
    expect(screen.getByRole("menuitem", { name: "Restore" })).toBeInTheDocument();
    expect(screen.getByRole("menuitem", { name: "Delete" })).toBeInTheDocument();
  });

  it("requires confirmation before permanently deleting an archived agent", async () => {
    openMenu(archivedAgent, true);
    fireEvent.click(screen.getByRole("menuitem", { name: "Delete" }));
    expect(mockDeleteAgent).not.toHaveBeenCalled();
    fireEvent.click(screen.getByRole("button", { name: "Permanently delete" }));
    await waitFor(() => expect(mockDeleteAgent).toHaveBeenCalledWith("agent-2"));
  });
});
