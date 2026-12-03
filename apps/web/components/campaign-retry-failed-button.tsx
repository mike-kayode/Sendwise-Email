"use client";

import { useMutation, useQueryClient } from "@tanstack/react-query";
import { RotateCcw } from "lucide-react";
import { apiFetch, type Campaign } from "@/lib/auth";
import { useAuthStore } from "@/stores/auth";
import { Button } from "@/components/ui/button";
import { useToast } from "@/components/ui/use-toast";

type CampaignRetryFailedButtonProps = {
  campaign: Pick<Campaign, "id" | "name" | "status">;
};

const retryableStatuses = new Set(["sending", "completed", "failed"]);
const authorizedRoles = new Set(["owner", "admin"]);

export function CampaignRetryFailedButton({ campaign }: CampaignRetryFailedButtonProps) {
  const role = useAuthStore((state) => state.organization?.role);
  const queryClient = useQueryClient();
  const { toast } = useToast();
  const retry = useMutation({
    mutationFn: () =>
      apiFetch<{ retried: number }>(`/campaigns/${campaign.id}/retry-failed`, { method: "POST" }),
    onSuccess: async ({ retried }) => {
      await Promise.all([
        queryClient.invalidateQueries({ queryKey: ["campaign-report", campaign.id] }),
        queryClient.invalidateQueries({ queryKey: ["campaign-recipients", campaign.id] }),
        queryClient.invalidateQueries({ queryKey: ["campaign", campaign.id] }),
        queryClient.invalidateQueries({ queryKey: ["campaigns"] }),
      ]);
      toast({
        title: retried > 0 ? "Retry queued" : "No eligible failures",
        description:
          retried > 0
            ? `${retried} transport-rejected recipient${retried === 1 ? " was" : "s were"} queued. Suppression, unsubscribe, and warm-up checks still apply.`
            : "No KumoMTA-rejected, subscribed, unsuppressed recipients are eligible to retry.",
      });
    },
    onError: (error) => {
      toast({
        title: "Could not retry failed recipients",
        description: error instanceof Error ? error.message : "The campaign recipients could not be retried.",
        variant: "destructive",
      });
    },
  });

  if (!authorizedRoles.has(role ?? "") || !retryableStatuses.has(campaign.status)) {
    return null;
  }

  const retryFailed = () => {
    if (
      retry.isPending ||
      !window.confirm(
        `Retry eligible KumoMTA transport failures for "${campaign.name}"? Hard bounces, suppressions, unsubscribes, and accepted messages will not be resent.`,
      )
    ) {
      return;
    }
    retry.mutate();
  };

  return (
    <Button
      type="button"
      variant="secondary"
      size="sm"
      aria-label={`Retry failed recipients for campaign ${campaign.name}`}
      disabled={retry.isPending}
      onClick={retryFailed}
    >
      <RotateCcw className="h-4 w-4" />
      {retry.isPending ? "Queueing..." : "Retry failed recipients"}
    </Button>
  );
}
