"use client";

import * as React from "react";

import { CheckIcon, RefreshCwIcon, XIcon } from "lucide-react";
import { toast } from "sonner";

import { Alert, AlertDescription } from "@/components/ui/alert";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card";
import {
  Dialog,
  DialogClose,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { Empty, EmptyDescription, EmptyHeader, EmptyTitle } from "@/components/ui/empty";
import { Skeleton } from "@/components/ui/skeleton";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table";
import { Textarea } from "@/components/ui/textarea";
import { t } from "@/i18n";
import { ApiError, api, type ReviewDecision, type TaskChangeFileStatus, type TaskChangeSet } from "@/lib/api";
import { cn } from "@/lib/utils";

const FILE_STATUS_LABEL: Record<TaskChangeFileStatus, string> = {
  added: "Added",
  modified: "Modified",
  deleted: "Deleted",
  untracked: "Untracked",
  binary: "Binary",
};

const FILE_STATUS_VARIANT: Record<TaskChangeFileStatus, "default" | "secondary" | "destructive" | "outline"> = {
  added: "default",
  modified: "secondary",
  deleted: "destructive",
  untracked: "outline",
  binary: "outline",
};

// A 2 MiB patch can be tens of thousands of lines. Rendering every one freezes
// the tab, so the viewer draws a bounded window and says how much it hid.
const MAX_RENDERED_DIFF_LINES = 4_000;

// diffLineClass tints one unified-diff line. Headers come first: "+++"/"---"
// would otherwise read as an addition/deletion.
function diffLineClass(line: string): string {
  if (line.startsWith("+++") || line.startsWith("---")) return "font-semibold text-muted-foreground";
  if (line.startsWith("@@")) return "bg-blue-500/10 text-blue-700 dark:text-blue-300";
  if (line.startsWith("+")) return "bg-emerald-500/10 text-emerald-700 dark:text-emerald-300";
  if (line.startsWith("-")) return "bg-red-500/10 text-red-700 dark:text-red-300";
  if (
    line.startsWith("diff ") ||
    line.startsWith("index ") ||
    line.startsWith("new file") ||
    line.startsWith("deleted file")
  ) {
    return "text-muted-foreground";
  }
  return "";
}

function reviewSubmitLabel(decision: ReviewDecision | null, submitting: boolean): string {
  if (submitting) return t("Recording…");
  return decision === "reject" ? t("Reject") : t("Approve");
}

// Changes tab (ANV-053): the task checkout diff against its base commit and the
// human approve/reject. A review is stored as a manual verification run, so the
// Checks tab shows it as soon as it mounts.
export function ChangeSetTab({ taskId }: { taskId: string }) {
  const [data, setData] = React.useState<TaskChangeSet | null>(null);
  const [missing, setMissing] = React.useState(false);
  const [error, setError] = React.useState<string | null>(null);
  const [refreshing, setRefreshing] = React.useState(false);
  const [decision, setDecision] = React.useState<ReviewDecision | null>(null);
  const [note, setNote] = React.useState("");
  const [submitting, setSubmitting] = React.useState(false);

  // The change set is not polled: each load recomputes and ships a patch of up
  // to 2 MiB, so the reviewer refreshes on demand instead.
  const load = React.useCallback(async () => {
    try {
      const result = await api.taskChangeSet(taskId);
      setData(result);
      setMissing(false);
      setError(null);
    } catch (e) {
      if (e instanceof ApiError && e.status === 404) {
        setData(null);
        setMissing(true);
        setError(null);
        return;
      }
      setError((e as Error).message);
    }
  }, [taskId]);

  React.useEffect(() => {
    setData(null);
    setMissing(false);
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

  const openReview = (next: ReviewDecision) => {
    if (!data || data.files.length === 0) return;
    setNote("");
    setDecision(next);
  };

  const submitReview = async () => {
    if (!decision || !data) return;
    const trimmed = note.trim();
    if (decision === "reject" && !trimmed) {
      toast.error(t("A rejection needs a note explaining what must change."));
      return;
    }
    setSubmitting(true);
    try {
      await api.reviewTaskChange(taskId, {
        decision,
        note: trimmed || undefined,
        // Pin the review to the head on screen; a newer commit is a conflict
        // instead of silently approving a tree nobody looked at.
        head_sha: data.head_sha || undefined,
      });
      toast.success(decision === "approve" ? t("Change set approved.") : t("Change set rejected."));
      setDecision(null);
      setNote("");
      await load();
    } catch (e) {
      toast.error((e as Error).message || t("Failed to record the review."));
    } finally {
      setSubmitting(false);
    }
  };

  if (missing) {
    return (
      <Empty>
        <EmptyHeader>
          <EmptyTitle>{t("No checkout")}</EmptyTitle>
          <EmptyDescription>
            {t("This task has no repository checkout, so there is no change set to review.")}
          </EmptyDescription>
        </EmptyHeader>
      </Empty>
    );
  }

  const diffLines = data?.diff ? data.diff.replace(/\n$/, "").split("\n") : [];
  const visibleLines = diffLines.slice(0, MAX_RENDERED_DIFF_LINES);
  const hiddenLines = diffLines.length - visibleLines.length;

  return (
    <div className="flex flex-col gap-4">
      {error ? (
        <Alert variant="destructive">
          <AlertDescription>
            {t("Failed to load the change set: {error}", { error })}
            <Button variant="outline" size="sm" onClick={() => void refresh()}>
              {t("Retry")}
            </Button>
          </AlertDescription>
        </Alert>
      ) : null}

      {!data && !error ? <Skeleton className="h-40 w-full" /> : null}

      {data ? (
        <>
          <Card>
            <CardHeader>
              <div className="flex flex-wrap items-start justify-between gap-2">
                <div className="min-w-0">
                  <CardTitle>{t("Change set")}</CardTitle>
                  <CardDescription>
                    {t("Everything this task changed against the base commit its checkout started from.")}
                  </CardDescription>
                </div>
                <div className="flex flex-wrap items-center gap-2">
                  <Button size="sm" variant="outline" onClick={() => void refresh()} disabled={refreshing}>
                    <RefreshCwIcon data-icon="inline-start" className={cn(refreshing && "animate-spin")} />
                    {t("Refresh")}
                  </Button>
                  <Button
                    size="sm"
                    onClick={() => openReview("approve")}
                    disabled={submitting || data.files.length === 0}
                  >
                    <CheckIcon data-icon="inline-start" />
                    {t("Approve")}
                  </Button>
                  <Button
                    size="sm"
                    variant="destructive"
                    onClick={() => openReview("reject")}
                    disabled={submitting || data.files.length === 0}
                  >
                    <XIcon data-icon="inline-start" />
                    {t("Reject")}
                  </Button>
                </div>
              </div>
            </CardHeader>
            <CardContent className="flex flex-wrap items-center gap-x-4 gap-y-2 text-sm">
              <span>{t("{count} files", { count: data.files.length })}</span>
              <span className="font-mono text-emerald-600 dark:text-emerald-400">+{data.total_added}</span>
              <span className="font-mono text-red-600 dark:text-red-400">-{data.total_deleted}</span>
              <span className="flex items-center gap-1 text-muted-foreground text-xs">
                <span>{t("Branch")}</span>
                <Badge variant="outline" className="font-mono">
                  {data.branch || t("—")}
                </Badge>
              </span>
              <span className="flex items-center gap-1 text-muted-foreground text-xs">
                <code className="rounded bg-muted px-1.5 py-0.5 font-mono" title={data.base_sha}>
                  {data.base_sha.slice(0, 12) || t("—")}
                </code>
                <span>→</span>
                <code className="rounded bg-muted px-1.5 py-0.5 font-mono" title={data.head_sha}>
                  {data.head_sha.slice(0, 12) || t("—")}
                </code>
              </span>
            </CardContent>
          </Card>

          <Card>
            <CardHeader>
              <CardTitle>{t("Files")}</CardTitle>
              <CardDescription>
                {t(
                  "Tracked files are diffed against the base commit; untracked files are listed with their line count.",
                )}
              </CardDescription>
            </CardHeader>
            <CardContent>
              {data.files.length === 0 ? (
                <Empty>
                  <EmptyHeader>
                    <EmptyTitle>{t("No changes")}</EmptyTitle>
                    <EmptyDescription>{t("The checkout matches its base commit.")}</EmptyDescription>
                  </EmptyHeader>
                </Empty>
              ) : (
                <Table>
                  <TableHeader>
                    <TableRow>
                      <TableHead>{t("Path")}</TableHead>
                      <TableHead>{t("Status")}</TableHead>
                      <TableHead className="text-right">{t("Added")}</TableHead>
                      <TableHead className="text-right">{t("Deleted")}</TableHead>
                    </TableRow>
                  </TableHeader>
                  <TableBody>
                    {data.files.map((file) => (
                      <TableRow key={file.path}>
                        <TableCell className="max-w-[32rem] whitespace-normal">
                          <code className="break-all font-mono text-xs">{file.path}</code>
                        </TableCell>
                        <TableCell>
                          <Badge variant={FILE_STATUS_VARIANT[file.status]}>{t(FILE_STATUS_LABEL[file.status])}</Badge>
                        </TableCell>
                        <TableCell className="text-right font-mono text-emerald-600 dark:text-emerald-400">
                          {file.added > 0 ? `+${file.added}` : "—"}
                        </TableCell>
                        <TableCell className="text-right font-mono text-red-600 dark:text-red-400">
                          {file.deleted > 0 ? `-${file.deleted}` : "—"}
                        </TableCell>
                      </TableRow>
                    ))}
                  </TableBody>
                </Table>
              )}
            </CardContent>
          </Card>

          <Card>
            <CardHeader>
              <CardTitle>{t("Unified diff")}</CardTitle>
              <CardDescription>{t("Tracked changes only; a file without a base version has no diff.")}</CardDescription>
            </CardHeader>
            <CardContent className="flex flex-col gap-3">
              {data.truncated ? (
                <Alert>
                  <AlertDescription>
                    {t("The diff exceeded 2 MiB and was truncated. Review the remaining files in the checkout.")}
                  </AlertDescription>
                </Alert>
              ) : null}
              {visibleLines.length === 0 ? (
                <Empty>
                  <EmptyHeader>
                    <EmptyTitle>{t("No diff")}</EmptyTitle>
                    <EmptyDescription>{t("There is no tracked change against the base commit.")}</EmptyDescription>
                  </EmptyHeader>
                </Empty>
              ) : (
                <div className="max-h-[36rem] overflow-auto rounded-md border bg-muted/20">
                  <pre className="min-w-max p-3 font-mono text-xs leading-5">
                    {visibleLines.map((line, index) => (
                      <span key={`${index}-${line}`} className={cn("block whitespace-pre", diffLineClass(line))}>
                        {line || " "}
                      </span>
                    ))}
                  </pre>
                </div>
              )}
              {hiddenLines > 0 ? (
                <p className="text-muted-foreground text-xs">
                  {t("Showing the first {shown} lines of {total}.", {
                    shown: visibleLines.length,
                    total: diffLines.length,
                  })}
                </p>
              ) : null}
            </CardContent>
          </Card>
        </>
      ) : null}

      <Dialog
        open={decision !== null}
        onOpenChange={(open) => {
          if (!open && !submitting) {
            setDecision(null);
            setNote("");
          }
        }}
      >
        <DialogContent>
          <DialogHeader>
            <DialogTitle>
              {decision === "approve" ? t("Approve this change set?") : t("Reject this change set?")}
            </DialogTitle>
            <DialogDescription>
              {decision === "approve"
                ? t("The approval is recorded as a manual verification run at the current head commit.")
                : t(
                    "A rejection is recorded as a failed manual verification run and needs a note explaining what must change.",
                  )}
            </DialogDescription>
          </DialogHeader>
          <div className="flex flex-col gap-2">
            <label className="font-medium text-sm" htmlFor="change-set-review-note">
              {decision === "reject" ? t("Note (required)") : t("Note (optional)")}
            </label>
            <Textarea
              id="change-set-review-note"
              value={note}
              onChange={(e) => setNote(e.target.value)}
              placeholder={
                decision === "reject"
                  ? t("What is wrong with this change set?")
                  : t("Anything the next reader should know.")
              }
              aria-invalid={decision === "reject" && note.trim() === ""}
            />
          </div>
          <DialogFooter>
            <DialogClose asChild>
              <Button variant="outline" disabled={submitting}>
                {t("Cancel")}
              </Button>
            </DialogClose>
            <Button
              variant={decision === "reject" ? "destructive" : "default"}
              onClick={() => void submitReview()}
              disabled={submitting || (decision === "reject" && note.trim() === "")}
            >
              {reviewSubmitLabel(decision, submitting)}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </div>
  );
}
