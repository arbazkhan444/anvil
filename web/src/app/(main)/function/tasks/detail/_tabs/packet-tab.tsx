"use client";

import * as React from "react";

import { CheckIcon, CopyIcon, DownloadIcon, RefreshCwIcon } from "lucide-react";
import { toast } from "sonner";

import { Markdown } from "@/components/markdown";
import { Alert, AlertDescription } from "@/components/ui/alert";
import { Button } from "@/components/ui/button";
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card";
import { Empty, EmptyDescription, EmptyHeader, EmptyTitle } from "@/components/ui/empty";
import { Skeleton } from "@/components/ui/skeleton";
import { t } from "@/i18n";
import { api, type TaskReviewPacket } from "@/lib/api";
import { formatShortDateTime } from "@/lib/format";
import { cn, copyText } from "@/lib/utils";

// Packet tab (ANV-054): the deterministic review packet. It is assembled from
// the task, its spec, runs and change-set metadata only — no model — so the
// operator reads exactly what the proof gate judges. The patch is omitted, so
// the packet stays small and the tab refreshes on demand.
export function PacketTab({ taskId }: { taskId: string }) {
  const [data, setData] = React.useState<TaskReviewPacket | null>(null);
  const [error, setError] = React.useState<string | null>(null);
  const [refreshing, setRefreshing] = React.useState(false);
  const [copied, setCopied] = React.useState(false);

  const load = React.useCallback(async () => {
    try {
      const result = await api.taskReviewPacket(taskId);
      setData(result);
      setError(null);
    } catch (e) {
      setError((e as Error).message);
    }
  }, [taskId]);

  React.useEffect(() => {
    setData(null);
    setError(null);
    void load();
  }, [load]);

  const refresh = async () => {
    setRefreshing(true);
    try {
      await load();
    } finally {
      setRefreshing(false);
    }
  };

  const copy = async () => {
    if (!data?.markdown) return;
    const ok = await copyText(data.markdown);
    if (ok) {
      setCopied(true);
      toast.success(t("Markdown copied"));
      setTimeout(() => setCopied(false), 1500);
    } else {
      toast.error(t("Copy failed; please select the text and copy it manually"));
    }
  };

  const download = () => {
    if (!data?.markdown) return;
    const blob = new Blob([data.markdown], { type: "text/markdown;charset=utf-8" });
    const url = URL.createObjectURL(blob);
    const anchor = document.createElement("a");
    anchor.href = url;
    anchor.download = `review-packet-${taskId}.md`;
    document.body.appendChild(anchor);
    anchor.click();
    anchor.remove();
    URL.revokeObjectURL(url);
  };

  return (
    <div className="flex flex-col gap-4">
      {error ? (
        <Alert variant="destructive">
          <AlertDescription>
            {t("Failed to load the review packet: {error}", { error })}
            <Button variant="outline" size="sm" onClick={() => void refresh()}>
              {t("Retry")}
            </Button>
          </AlertDescription>
        </Alert>
      ) : null}

      {!data && !error ? <Skeleton className="h-40 w-full" /> : null}

      {data ? (
        <Card>
          <CardHeader>
            <div className="flex flex-wrap items-start justify-between gap-2">
              <div className="min-w-0">
                <CardTitle>{t("Review packet")}</CardTitle>
                <CardDescription>
                  {t(
                    "A deterministic summary of the spec, change set, checks and reviews. The unified patch is omitted; the Changes tab carries the diff.",
                  )}
                </CardDescription>
              </div>
              <div className="flex flex-wrap items-center gap-2">
                {data.generated_at ? (
                  <span className="text-muted-foreground text-xs">
                    {t("Generated {time}", {
                      time: formatShortDateTime(data.generated_at, { year: true }),
                    })}
                  </span>
                ) : null}
                <Button size="sm" variant="outline" onClick={() => void refresh()} disabled={refreshing}>
                  <RefreshCwIcon data-icon="inline-start" className={cn(refreshing && "animate-spin")} />
                  {t("Refresh")}
                </Button>
                <Button size="sm" variant="outline" onClick={() => void copy()} disabled={!data.markdown}>
                  {copied ? <CheckIcon data-icon="inline-start" /> : <CopyIcon data-icon="inline-start" />}
                  {t("Copy")}
                </Button>
                <Button size="sm" variant="outline" onClick={download} disabled={!data.markdown}>
                  <DownloadIcon data-icon="inline-start" />
                  {t("Download")}
                </Button>
              </div>
            </div>
          </CardHeader>
          <CardContent>
            {data.markdown ? (
              <div className="max-h-[60vh] overflow-auto rounded-md border bg-muted/20 p-4">
                <Markdown text={data.markdown} />
              </div>
            ) : (
              <Empty>
                <EmptyHeader>
                  <EmptyTitle>{t("No packet yet")}</EmptyTitle>
                  <EmptyDescription>
                    {t("The packet appears once the task has a spec, checks or a checkout to summarise.")}
                  </EmptyDescription>
                </EmptyHeader>
              </Empty>
            )}
          </CardContent>
        </Card>
      ) : null}
    </div>
  );
}
