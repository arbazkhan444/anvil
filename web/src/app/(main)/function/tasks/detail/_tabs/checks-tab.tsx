"use client";

import * as React from "react";

import { DownloadIcon, MessageSquareIcon } from "lucide-react";
import { useRouter } from "next/navigation";
import { toast } from "sonner";

import { Alert, AlertDescription } from "@/components/ui/alert";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card";
import { Empty, EmptyDescription, EmptyHeader, EmptyTitle } from "@/components/ui/empty";
import { NativeSelect, NativeSelectOption } from "@/components/ui/native-select";
import { Skeleton } from "@/components/ui/skeleton";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table";
import { t } from "@/i18n";
import {
  api,
  type TaskDomain,
  type TaskSpec,
  type VerificationList,
  type VerificationRun,
  type VerificationStatus,
} from "@/lib/api";
import { formatDurationMs } from "@/lib/format";
import { setVisibleInterval } from "@/lib/polling";

const STATUS_LABEL: Record<VerificationStatus, string> = {
  pass: "Passed",
  fail: "Failed",
  error: "Error",
  skipped: "Skipped",
};

const STATUS_VARIANT: Record<VerificationStatus, "default" | "secondary" | "destructive" | "outline"> = {
  pass: "default",
  fail: "destructive",
  error: "destructive",
  skipped: "outline",
};

const SPEC_STATUS_VARIANT: Record<TaskSpec["status"], "default" | "secondary" | "outline"> = {
  draft: "secondary",
  approved: "default",
  superseded: "outline",
};

function specStatusLabel(status: TaskSpec["status"]) {
  switch (status) {
    case "draft":
      return t("Draft");
    case "approved":
      return t("Approved");
    default:
      return t("Superseded");
  }
}

// Checks tab (ANV-030): the task's spec, its workload domain, and every check the
// agent ran with the stored log/report/screenshot. Runs are written by the worker
// mid-task, so the tab polls while visible.
export function ChecksTab({ taskId, taskName = "" }: { taskId: string; taskName?: string }) {
  const router = useRouter();
  const [data, setData] = React.useState<VerificationList | null>(null);
  const [error, setError] = React.useState<string | null>(null);
  const [approving, setApproving] = React.useState(false);
  const [startingIntake, setStartingIntake] = React.useState(false);
  const [savingDomain, setSavingDomain] = React.useState(false);
  const [downloading, setDownloading] = React.useState<number | null>(null);

  const load = React.useCallback(() => {
    api
      .taskVerifications(taskId)
      .then((result) => {
        setData(result);
        setError(null);
      })
      .catch((e: unknown) => setError((e as Error).message));
  }, [taskId]);

  React.useEffect(() => {
    // Reset the previous task's data before the first fetch of this one.
    setData(null);
    setError(null);
    void load();
    return setVisibleInterval(load, 10_000);
  }, [load]);

  const approve = async () => {
    setApproving(true);
    try {
      const spec = await api.approveTaskSpec(taskId);
      setData((prev) => (prev ? { ...prev, spec } : prev));
      toast.success(t("Spec approved. It is now the task's contract."));
    } catch (e) {
      toast.error((e as Error).message || t("Failed to approve the spec."));
    } finally {
      setApproving(false);
    }
  };

  // Start intake (ANV-052): one task-bound conversation with the read-only
  // intake agent. The button is offered while there is no spec or only a draft.
  const startIntake = async () => {
    setStartingIntake(true);
    try {
      const name = taskName.trim() || t("task {id}", { id: taskId });
      const conversation = await api.startTaskIntake(taskId, `Intake: ${name}`);
      router.push(`/chat?c=${conversation.id}`);
    } catch (e) {
      toast.error((e as Error).message || t("Failed to start intake."));
    } finally {
      setStartingIntake(false);
    }
  };

  const changeDomain = async (next: TaskDomain) => {
    if (!data || next === data.domain) return;
    setSavingDomain(true);
    try {
      const result = await api.setTaskDomain(taskId, next);
      setData((prev) => (prev ? { ...prev, domain: result.domain } : prev));
      toast.success(t("Task domain updated."));
    } catch (e) {
      toast.error((e as Error).message || t("Failed to update the task domain."));
    } finally {
      setSavingDomain(false);
    }
  };

  const download = async (run: VerificationRun) => {
    setDownloading(run.id);
    try {
      await api.downloadVerificationEvidence(taskId, run.id);
    } catch (e) {
      toast.error((e as Error).message || t("Failed to download the evidence."));
    } finally {
      setDownloading(null);
    }
  };

  const spec = data?.spec ?? null;
  const runs = data ? [...data.runs].reverse() : [];
  const head = data?.checkout.head_sha ?? "";

  return (
    <div className="flex flex-col gap-4">
      {error ? (
        <Alert variant="destructive">
          <AlertDescription>
            {t("Failed to load checks: {error}", { error })}
            <Button variant="outline" size="sm" onClick={load}>
              {t("Retry")}
            </Button>
          </AlertDescription>
        </Alert>
      ) : null}

      {!data && !error ? <Skeleton className="h-40 w-full" /> : null}

      {data ? (
        <>
          <div className="flex flex-wrap items-center gap-2">
            <span className="font-medium text-sm">{t("Task domain")}</span>
            <NativeSelect
              size="sm"
              value={data.domain}
              disabled={savingDomain}
              aria-label={t("Task domain")}
              onChange={(e) => void changeDomain(e.target.value as TaskDomain)}
            >
              <NativeSelectOption value="code">{t("Code — builds and tests")}</NativeSelectOption>
              <NativeSelectOption value="pentest">{t("Pentest — security tools")}</NativeSelectOption>
            </NativeSelect>
            <p className="text-muted-foreground text-xs">
              {t("Code tasks add build, test and verification checks; pentest tasks keep the security toolset.")}
            </p>
          </div>

          <Card>
            <CardHeader>
              <div className="flex flex-wrap items-start justify-between gap-2">
                <div className="min-w-0">
                  <CardTitle>{t("Spec")}</CardTitle>
                  <CardDescription>
                    {t("The problem statement and acceptance criteria that define what this task must prove.")}
                  </CardDescription>
                </div>
                <div className="flex flex-wrap items-center gap-2">
                  {spec ? (
                    <Badge variant={SPEC_STATUS_VARIANT[spec.status]}>{specStatusLabel(spec.status)}</Badge>
                  ) : null}
                  {!spec || spec.status === "draft" ? (
                    <Button size="sm" variant="outline" onClick={() => void startIntake()} disabled={startingIntake}>
                      <MessageSquareIcon data-icon="inline-start" />
                      {startingIntake ? t("Starting…") : t("Start intake")}
                    </Button>
                  ) : null}
                  {spec?.status === "draft" ? (
                    <Button size="sm" onClick={() => void approve()} disabled={approving}>
                      {approving ? t("Approving…") : t("Approve")}
                    </Button>
                  ) : null}
                </div>
              </div>
            </CardHeader>
            <CardContent className="flex flex-col gap-4">
              {!spec ? (
                <Empty>
                  <EmptyHeader>
                    <EmptyTitle>{t("No spec yet")}</EmptyTitle>
                    <EmptyDescription>
                      {t(
                        "The agent drafts a spec before it runs checks. Once a draft exists, approve it here to make it the task's contract.",
                      )}
                    </EmptyDescription>
                  </EmptyHeader>
                </Empty>
              ) : (
                <>
                  <div className="flex flex-col gap-1">
                    <span className="font-medium text-muted-foreground text-xs uppercase">{t("Problem")}</span>
                    <p className="whitespace-pre-wrap break-words text-sm">{spec.problem || t("—")}</p>
                  </div>
                  {spec.scope ? (
                    <div className="flex flex-col gap-1">
                      <span className="font-medium text-muted-foreground text-xs uppercase">{t("Scope")}</span>
                      <p className="whitespace-pre-wrap break-words text-sm">{spec.scope}</p>
                    </div>
                  ) : null}
                  <div className="flex flex-col gap-2">
                    <span className="font-medium text-muted-foreground text-xs uppercase">
                      {t("Acceptance criteria")}
                    </span>
                    {spec.acceptance.length === 0 ? (
                      <p className="text-muted-foreground text-sm">{t("No acceptance criteria.")}</p>
                    ) : (
                      <ol className="flex flex-col gap-2">
                        {spec.acceptance.map((criterion) => (
                          <li key={criterion.id} className="flex flex-col gap-0.5 rounded-md border px-3 py-2">
                            <div className="flex flex-wrap items-baseline gap-2">
                              <code className="rounded bg-muted px-1.5 py-0.5 font-mono text-xs">{criterion.id}</code>
                              <span className="break-words text-sm">{criterion.text}</span>
                            </div>
                            {criterion.test_hint ? (
                              <code className="break-all font-mono text-muted-foreground text-xs">
                                {criterion.test_hint}
                              </code>
                            ) : null}
                          </li>
                        ))}
                      </ol>
                    )}
                  </div>
                </>
              )}
            </CardContent>
          </Card>

          <Card>
            <CardHeader>
              <div className="flex flex-wrap items-start justify-between gap-2">
                <div className="min-w-0">
                  <CardTitle>{t("Verification runs")}</CardTitle>
                  <CardDescription>
                    {t("Every check the agent ran for this task, newest first, with its stored evidence.")}
                  </CardDescription>
                </div>
                <div className="flex items-center gap-2 text-muted-foreground text-xs">
                  {head ? (
                    <code className="rounded bg-muted px-1.5 py-0.5 font-mono" title={head}>
                      {head.slice(0, 12)}
                    </code>
                  ) : null}
                  <span>{t("{count} runs", { count: data.runs.length })}</span>
                </div>
              </div>
            </CardHeader>
            <CardContent>
              {runs.length === 0 ? (
                <Empty>
                  <EmptyHeader>
                    <EmptyTitle>{t("No checks yet")}</EmptyTitle>
                    <EmptyDescription>
                      {t("Checks appear here when the agent runs a build, test or verification command for this task.")}
                    </EmptyDescription>
                  </EmptyHeader>
                </Empty>
              ) : (
                <Table>
                  <TableHeader>
                    <TableRow>
                      <TableHead>{t("Kind")}</TableHead>
                      <TableHead>{t("Criterion")}</TableHead>
                      <TableHead>{t("Status")}</TableHead>
                      <TableHead>{t("Duration")}</TableHead>
                      <TableHead>{t("Command")}</TableHead>
                      <TableHead className="text-right">{t("Evidence")}</TableHead>
                    </TableRow>
                  </TableHeader>
                  <TableBody>
                    {runs.map((run) => (
                      <TableRow key={run.id}>
                        <TableCell className="whitespace-nowrap font-medium">{run.kind}</TableCell>
                        <TableCell>
                          {run.criterion_id ? (
                            <code className="rounded bg-muted px-1.5 py-0.5 font-mono text-xs">{run.criterion_id}</code>
                          ) : (
                            <span className="text-muted-foreground">—</span>
                          )}
                        </TableCell>
                        <TableCell>
                          <Badge variant={STATUS_VARIANT[run.status]}>{t(STATUS_LABEL[run.status])}</Badge>
                        </TableCell>
                        <TableCell className="whitespace-nowrap">{formatDurationMs(run.duration_ms)}</TableCell>
                        <TableCell className="max-w-[24rem] whitespace-normal">
                          {run.command ? (
                            <code className="break-all font-mono text-xs">{run.command}</code>
                          ) : (
                            <span className="text-muted-foreground">—</span>
                          )}
                        </TableCell>
                        <TableCell className="text-right">
                          {run.evidence_id ? (
                            <Button
                              size="sm"
                              variant="outline"
                              disabled={downloading === run.id}
                              onClick={() => void download(run)}
                            >
                              <DownloadIcon data-icon="inline-start" />
                              {t("Download")}
                            </Button>
                          ) : (
                            <span className="text-muted-foreground text-xs">{t("None")}</span>
                          )}
                        </TableCell>
                      </TableRow>
                    ))}
                  </TableBody>
                </Table>
              )}
            </CardContent>
          </Card>
        </>
      ) : null}
    </div>
  );
}
