"use client";

import * as React from "react";

import Link from "next/link";

import { ExternalLinkIcon, FileCheck2, ListChecksIcon, Loader2Icon, RefreshCwIcon } from "lucide-react";
import { toast } from "sonner";

import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card, CardContent } from "@/components/ui/card";
import { t } from "@/i18n";
import { api, type SpecListItem } from "@/lib/api";
import { formatShortDateTime } from "@/lib/format";

type SpecStatusFilter = "" | "draft" | "approved";

const STATUS_FILTERS: { value: SpecStatusFilter; label: string }[] = [
  { value: "", label: "All" },
  { value: "draft", label: "Draft" },
  { value: "approved", label: "Approved" },
];

const STATUS_VARIANT: Record<SpecListItem["status"], "default" | "secondary" | "outline"> = {
  draft: "secondary",
  approved: "default",
  superseded: "outline",
};

function statusLabel(status: SpecListItem["status"]) {
  switch (status) {
    case "draft":
      return t("Draft");
    case "approved":
      return t("Approved");
    default:
      return t("Superseded");
  }
}

// Specs (ANV-030): every task's problem statement in one list. Drafts are
// approved here; the full acceptance criteria stay on the task's Checks tab.
export default function SpecsPage() {
  const [specs, setSpecs] = React.useState<SpecListItem[]>([]);
  const [status, setStatus] = React.useState<SpecStatusFilter>("");
  const [loading, setLoading] = React.useState(true);
  const [loadError, setLoadError] = React.useState<string | null>(null);
  const [approving, setApproving] = React.useState<number | null>(null);
  const aliveRef = React.useRef(true);

  React.useEffect(() => {
    aliveRef.current = true;
    return () => {
      aliveRef.current = false;
    };
  }, []);

  const load = React.useCallback(async () => {
    setLoading(true);
    setLoadError(null);
    try {
      const list = await api.listSpecs(status ? { status } : undefined);
      if (!aliveRef.current) return;
      setSpecs(list);
    } catch (e) {
      if (aliveRef.current) setLoadError(e instanceof Error ? e.message : String(e));
    } finally {
      if (aliveRef.current) setLoading(false);
    }
  }, [status]);

  React.useEffect(() => {
    void load();
  }, [load]);

  async function approve(spec: SpecListItem) {
    setApproving(spec.task_id);
    try {
      await api.approveTaskSpec(spec.task_id);
      toast.success(t("Spec approved. It is now the task's contract."));
      await load();
    } catch (e) {
      toast.error(
        t("Failed to approve the spec: {error}", { error: e instanceof Error ? e.message : String(e) }),
      );
    } finally {
      if (aliveRef.current) setApproving(null);
    }
  }

  return (
    <div className="flex flex-1 flex-col gap-4 md:gap-6">
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div>
          <h1 className="text-xl font-semibold tracking-tight">{t("Specs")}</h1>
          <p className="text-muted-foreground text-sm">
            {t("Problem statements and acceptance contracts across tasks")}
          </p>
        </div>
        <div className="flex gap-2">
          <Button variant="outline" asChild>
            <Link href="/function/tasks">
              <ExternalLinkIcon /> {t("Task list")}
            </Link>
          </Button>
          <Button variant="outline" onClick={() => void load()} disabled={loading}>
            <RefreshCwIcon className={loading ? "animate-spin" : ""} /> {t("Refresh")}
          </Button>
        </div>
      </div>

      <div className="flex flex-wrap gap-2" role="group" aria-label={t("Status")}>
        {STATUS_FILTERS.map((filter) => (
          <Button
            key={filter.value || "all"}
            size="sm"
            variant={status === filter.value ? "secondary" : "outline"}
            aria-pressed={status === filter.value}
            onClick={() => setStatus(filter.value)}
          >
            {t(filter.label)}
          </Button>
        ))}
      </div>

      {loading && specs.length === 0 ? (
        <p className="text-muted-foreground flex items-center gap-2 text-sm">
          <Loader2Icon className="size-4 animate-spin" /> {t("Loading…")}
        </p>
      ) : loadError ? (
        <Card>
          <CardContent className="flex flex-col items-start gap-3 p-4">
            <p className="text-destructive text-sm">
              {t("Failed to load specs: {error}", { error: loadError })}
            </p>
            <Button size="sm" variant="outline" onClick={() => void load()}>
              <RefreshCwIcon /> {t("Retry")}
            </Button>
          </CardContent>
        </Card>
      ) : specs.length === 0 ? (
        <Card className="flex flex-col items-center gap-4 border-dashed p-10 text-center">
          <FileCheck2 className="text-muted-foreground size-8" />
          <div className="grid gap-1">
            <p className="font-medium">{status ? t("No specs match this filter.") : t("No specs yet")}</p>
            <p className="text-muted-foreground max-w-md text-sm">
              {t(
                "Specs are drafted by the intake agent on a code task; approve one to make it the task's contract.",
              )}
            </p>
          </div>
          <Button variant="outline" asChild>
            <Link href="/function/tasks">
              <ExternalLinkIcon /> {t("Task list")}
            </Link>
          </Button>
        </Card>
      ) : (
        <div className="flex flex-col gap-3">
          {specs.map((spec) => {
            const busy = approving === spec.task_id;
            const href = `/function/tasks/detail?id=${encodeURIComponent(String(spec.task_id))}&tab=checks`;
            return (
              <Card key={spec.task_id}>
                <CardContent className="flex flex-col gap-3 p-4">
                  <div className="flex flex-wrap items-start gap-3">
                    <FileCheck2 className="text-muted-foreground mt-0.5 size-4 shrink-0" />
                    <div className="min-w-0 flex-1">
                      <div className="flex flex-wrap items-center gap-2">
                        <Link href={href} className="font-medium hover:underline">
                          {spec.task_name || t("Untitled task")}
                        </Link>
                        <Badge variant="outline" className="font-normal">
                          {spec.domain === "code" ? t("Code") : t("Pentest")}
                        </Badge>
                        <Badge variant={STATUS_VARIANT[spec.status]}>{statusLabel(spec.status)}</Badge>
                      </div>
                      <p className="text-muted-foreground mt-1 line-clamp-2 text-sm">
                        {spec.problem || t("No problem statement yet")}
                      </p>
                      <div className="text-muted-foreground mt-2 flex flex-wrap items-center gap-x-3 gap-y-1 text-xs">
                        <span className="inline-flex items-center gap-1">
                          <ListChecksIcon className="size-3" />
                          {t("{count} acceptance criteria", { count: spec.criteria })}
                        </span>
                        <span>{t("Updated {time}", { time: formatShortDateTime(spec.updated_at) })}</span>
                        {spec.approved_at && (
                          <span>{t("Approved at {time}", { time: formatShortDateTime(spec.approved_at) })}</span>
                        )}
                      </div>
                      {spec.touch_list.length > 0 && (
                        <div className="mt-2 flex flex-wrap gap-1">
                          {spec.touch_list.map((path) => (
                            <Badge key={path} variant="secondary" className="font-mono text-xs font-normal">
                              {path}
                            </Badge>
                          ))}
                        </div>
                      )}
                    </div>
                    <div className="flex flex-wrap gap-2">
                      {spec.status === "draft" && (
                        <Button size="sm" disabled={busy} onClick={() => void approve(spec)}>
                          {busy ? <Loader2Icon className="animate-spin" /> : <FileCheck2 />} {t("Approve")}
                        </Button>
                      )}
                      <Button size="sm" variant="outline" asChild>
                        <Link href={href}>
                          <ExternalLinkIcon /> {t("Open task")}
                        </Link>
                      </Button>
                    </div>
                  </div>
                </CardContent>
              </Card>
            );
          })}
        </div>
      )}
    </div>
  );
}
