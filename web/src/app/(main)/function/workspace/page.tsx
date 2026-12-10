"use client";

import * as React from "react";

import {
  DownloadIcon,
  EyeIcon,
  FileIcon,
  FolderIcon,
  FolderPlusIcon,
  GitBranchIcon,
  GitCommitIcon,
  HardDriveIcon,
  PencilIcon,
  RefreshCwIcon,
  SaveIcon,
  Trash2Icon,
  UploadIcon,
} from "lucide-react";
import { toast } from "sonner";

import { Button } from "@/components/ui/button";
import { Card, CardContent } from "@/components/ui/card";
import { Dialog, DialogContent, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { Input } from "@/components/ui/input";
import { Sheet, SheetContent, SheetFooter, SheetHeader, SheetTitle } from "@/components/ui/sheet";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { Textarea } from "@/components/ui/textarea";
import { useQueryState } from "@/hooks/use-query-state";
import { t } from "@/i18n";
import { ApiError, api, type WorkspaceChange } from "@/lib/api";
import { formatBytes, formatShortDateTime } from "@/lib/format";
import { updateQuery } from "@/lib/navigation";
import type { WorkspaceEntry, WorkspaceFile } from "@/lib/types";
import { cn } from "@/lib/utils";

import {
  WorkspaceImagePreview,
  WorkspaceNoPreview,
  WorkspaceTailPreview,
  WorkspaceTextPreview,
} from "./_components/file-preview";
import { workspaceImageType, workspacePreviewKind } from "./_state/file-preview";
import {
  initialWorkspacePageState,
  type WorkspaceEditorMode,
  workspacePageReducer,
} from "./_state/workspace-page.reducer";

/**
 * What the file sheet shows: an image, the text preview and editor, the end of
 * a file over the server's read limit, or a download prompt.
 */
function sheetView(file: WorkspaceFile): "image" | "text" | "tail" | "none" {
  if (workspaceImageType(file.path)) return "image";
  if (file.too_large) return "tail";
  if (file.binary) return "none";
  return "text";
}

/**
 * Orders checkout changes newest first. git status carries no timestamps, so
 * "newest" is when this browser first saw the path; a path already on screen
 * keeps its place across refreshes, and a genuinely new change goes to the top.
 */
function orderChanges(changes: WorkspaceChange[], seen: Map<string, number>): WorkspaceChange[] {
  const present = new Set(changes.map((c) => c.path));
  for (const path of [...seen.keys()]) if (!present.has(path)) seen.delete(path);
  const now = Date.now();
  changes.forEach((c, i) => {
    if (!seen.has(c.path)) seen.set(c.path, now + i);
  });
  return [...changes].sort((a, b) => (seen.get(b.path) ?? 0) - (seen.get(a.path) ?? 0));
}

/** Human label for git's XY porcelain status code. */
function changeLabel(status: string): string {
  if (status === "??") return t("Untracked");
  const code = status.trim().charAt(0);
  if (code === "M") return t("Modified");
  if (code === "A") return t("Added");
  if (code === "D") return t("Deleted");
  if (code === "R") return t("Renamed");
  if (code === "C") return t("Copied");
  if (code === "U") return t("Conflicted");
  return status.trim() || t("Changed");
}

/** Tailwind tone for git's XY porcelain status code. */
function changeTone(status: string): string {
  if (status === "??") return "text-blue-600";
  if (status.trim().charAt(0) === "D") return "text-destructive";
  return "text-amber-600";
}

export default function WorkspacePage() {
  const [urlPath, setUrlPath] = useQueryState("path", "");
  const [urlTask] = useQueryState("task_id", "");
  const taskId = urlTask.trim();
  const [state, dispatch] = React.useReducer(workspacePageReducer, urlPath, (initialPath) => ({
    ...initialWorkspacePageState,
    path: initialPath,
  }));
  React.useEffect(() => {
    dispatch({ type: "pathChanged", path: urlPath });
  }, [urlPath]);
  const path = urlPath;
  const navigateTo = React.useCallback(
    (nextPath: string) => {
      setUrlPath(nextPath);
      dispatch({ type: "pathChanged", path: nextPath });
    },
    [setUrlPath],
  );
  const { list } = state;
  const { items: entries } = list;
  // Counts as loading until the first listing settles (the list starts out idle).
  const loading = list.loading || !list.loaded;
  const { editor: edit, mkdir } = state;
  const uploadRef = React.useRef<HTMLInputElement>(null);

  // Pending changes of a task checkout, with the first-seen clock orderChanges
  // uses. A change list only exists for a checkout; the shared work dir has none.
  const [changed, setChanged] = React.useState<WorkspaceChange[]>([]);
  const changeSeen = React.useRef(new Map<string, number>());
  const [commitOpen, setCommitOpen] = React.useState(false);
  const [commitMessage, setCommitMessage] = React.useState("");
  const [committing, setCommitting] = React.useState(false);

  const loadSequence = React.useRef(0);
  const load = React.useCallback(
    (p: string) => {
      const sequence = ++loadSequence.current;
      dispatch({ type: "list/loadStarted" });
      api
        .workspaceList(p, taskId || undefined)
        .then((r) => {
          if (sequence !== loadSequence.current) return;
          dispatch({ type: "directoryLoaded", path: r.path, entries: r.entries });
          if ("changed" in r) {
            setChanged(orderChanges(r.changed ?? [], changeSeen.current));
          } else {
            changeSeen.current.clear();
            setChanged([]);
          }
        })
        .catch((e) => toast.error(t("Failed to read directory: {error}", { error: (e as Error).message })))
        .finally(() => {
          if (sequence === loadSequence.current) dispatch({ type: "list/loadFinished" });
        });
    },
    [taskId],
  );

  React.useEffect(() => {
    load(path);
    return () => {
      loadSequence.current++;
    };
  }, [load, path]);

  const crumbs = React.useMemo(() => {
    const parts = path ? path.split("/") : [];
    const acc: { name: string; path: string }[] = [{ name: t("Workspace"), path: "" }];
    let cur = "";
    for (const part of parts) {
      cur = cur ? `${cur}/${part}` : part;
      acc.push({ name: part, path: cur });
    }
    return acc;
  }, [path]);

  const openFile = (e: WorkspaceEntry) => {
    // An image skips /workspace/read, which would read up to 2 MiB only to report it as binary.
    if (workspaceImageType(e.path)) {
      dispatch({ type: "fileOpened", file: { path: e.path, size: e.size, binary: true } });
      return;
    }
    api
      .workspaceRead(e.path, taskId || undefined)
      .then((f) => dispatch({ type: "fileOpened", file: f }))
      .catch((err) => toast.error(t("Failed to open file: {error}", { error: (err as Error).message })));
  };

  // A changed entry is either a file (open the sheet) or an untracked directory
  // (git reports its trailing slash; browse into it).
  const openChanged = (changePath: string) => {
    if (changePath.endsWith("/")) {
      navigateTo(changePath.replace(/\/+$/, ""));
      return;
    }
    openFile({ name: changePath.split("/").pop() ?? changePath, path: changePath, dir: false, size: 0, mtime: 0 });
  };

  const saveFile = () => {
    if (!edit) return;
    dispatch({ type: "saveStarted" });
    api
      .workspaceWrite(edit.file.path, edit.content, taskId || undefined)
      .then(() => {
        toast.success(t("Saved"));
        dispatch({ type: "saveSucceeded" });
        load(path);
      })
      .catch((err) => {
        toast.error(t("Save failed: {error}", { error: (err as Error).message }));
        dispatch({ type: "saveFailed" });
      });
  };

  const del = (e: WorkspaceEntry) => {
    const question = e.dir
      ? t('Confirm deleting directory "{name}"? (including everything inside)', { name: e.name })
      : t('Confirm deleting file "{name}"?', { name: e.name });
    if (!window.confirm(question)) return;
    api
      .workspaceDelete(e.path, taskId || undefined)
      .then(() => {
        toast.success(t("Deleted"));
        load(path);
      })
      .catch((err) => toast.error(t("Delete failed: {error}", { error: (err as Error).message })));
  };

  const doUpload = (files: FileList | null) => {
    if (!files || files.length === 0) return;
    api
      .workspaceUpload(path, Array.from(files), taskId || undefined)
      .then((r) => {
        toast.success(t("Uploaded {count} files", { count: r.uploaded }));
        load(path);
      })
      .catch((err) => toast.error(t("Upload failed: {error}", { error: (err as Error).message })))
      .finally(() => {
        if (uploadRef.current) uploadRef.current.value = "";
      });
  };

  const doMkdir = () => {
    const name = mkdir.name.trim();
    if (!name) return;
    const target = path ? `${path}/${name}` : name;
    api
      .workspaceMkdir(target, taskId || undefined)
      .then(() => {
        toast.success(t("Directory created"));
        dispatch({ type: "directoryCreated" });
        load(path);
      })
      .catch((err) => toast.error(t("Create failed: {error}", { error: (err as Error).message })));
  };

  const doCommit = () => {
    const message = commitMessage.trim();
    if (!taskId || !message || committing) return;
    setCommitting(true);
    api
      .commitCheckout(taskId, message)
      .then((r) => {
        toast.success(t("Committed {sha}", { sha: r.head_sha.slice(0, 7) }));
        setCommitOpen(false);
        setCommitMessage("");
        changeSeen.current.clear();
        load(path);
      })
      .catch((err) => {
        if (err instanceof ApiError && err.status === 409) toast.error(t("Nothing to commit"));
        else toast.error(t("Commit failed: {error}", { error: (err as Error).message }));
      })
      .finally(() => setCommitting(false));
  };

  // Leaving the checkout drops both query parameters: a checkout path does not
  // exist in the shared work dir, so starting it at the root is the only
  // sensible landing.
  const leaveCheckout = () => {
    updateQuery({ task_id: null, path: null });
    dispatch({ type: "pathChanged", path: "" });
  };

  const view = edit && sheetView(edit.file);

  return (
    <div className="flex flex-col gap-4">
      {taskId !== "" && (
        <div className="flex flex-wrap items-center gap-2 rounded-md border border-amber-500/40 bg-amber-500/10 px-3 py-2 text-sm">
          <GitBranchIcon className="size-4 shrink-0 text-amber-600" />
          <span className="font-medium">{t("Task checkout #{id}", { id: taskId })}</span>
          <span className="text-muted-foreground">
            {t("You are editing this task's git checkout, not the shared work dir.")}
          </span>
          <Button variant="ghost" size="sm" className="ml-auto" onClick={leaveCheckout}>
            {t("Back to shared workspace")}
          </Button>
        </div>
      )}

      {/* Header: breadcrumb + actions */}
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div className="flex min-w-0 items-center gap-1 text-sm">
          <HardDriveIcon className="text-muted-foreground mr-1 size-4 shrink-0" />
          {crumbs.map((c, i) => (
            <React.Fragment key={c.path}>
              {i > 0 && <span className="text-muted-foreground">/</span>}
              <button
                type="button"
                onClick={() => navigateTo(c.path)}
                className={cn(
                  "max-w-[160px] truncate rounded px-1.5 py-0.5 hover:bg-accent",
                  i === crumbs.length - 1 ? "text-foreground font-medium" : "text-muted-foreground",
                )}
              >
                {c.name}
              </button>
            </React.Fragment>
          ))}
        </div>
        <div className="flex items-center gap-2">
          {taskId !== "" && (
            <Button variant="outline" size="sm" onClick={() => setCommitOpen(true)}>
              <GitCommitIcon /> {t("Commit")}
            </Button>
          )}
          <Button variant="outline" size="sm" onClick={() => dispatch({ type: "mkdirOpenChanged", open: true })}>
            <FolderPlusIcon /> {t("New folder")}
          </Button>
          <Button variant="outline" size="sm" onClick={() => uploadRef.current?.click()}>
            <UploadIcon /> {t("Upload")}
          </Button>
          <Button variant="ghost" size="icon" className="size-8" onClick={() => load(path)} title={t("Refresh")}>
            <RefreshCwIcon className={cn("size-4", loading && "animate-spin")} />
          </Button>
          <input ref={uploadRef} type="file" multiple className="hidden" onChange={(e) => doUpload(e.target.files)} />
        </div>
      </div>

      {taskId !== "" && (
        <Card>
          <CardContent className="p-0">
            <div className="flex items-center gap-2 border-b px-4 py-2 text-sm font-medium">
              <GitBranchIcon className="text-muted-foreground size-4" />
              {t("Changed files")}
              <span className="text-muted-foreground text-xs">{changed.length}</span>
            </div>
            <div className="max-h-64 overflow-auto">
              {changed.length === 0 ? (
                <p className="text-muted-foreground p-4 text-sm">{t("No changes")}</p>
              ) : (
                changed.map((c) => {
                  const deleted = c.status.trim().startsWith("D");
                  return (
                    <button
                      key={c.path}
                      type="button"
                      onClick={() => openChanged(c.path)}
                      className="flex w-full items-center gap-2 px-4 py-1.5 text-left hover:bg-accent"
                    >
                      <span className={cn("w-20 shrink-0 font-mono text-[10px] uppercase", changeTone(c.status))}>
                        {changeLabel(c.status)}
                      </span>
                      <span className={cn("truncate font-mono text-xs", deleted && "line-through opacity-60")}>
                        {c.path}
                      </span>
                    </button>
                  );
                })
              )}
            </div>
          </CardContent>
        </Card>
      )}

      <Card>
        <CardContent className="p-0">
          <Table>
            <TableHeader>
              <TableRow>
                <TableHead>{t("Name")}</TableHead>
                <TableHead className="w-28 text-right">{t("Size")}</TableHead>
                <TableHead className="w-40">{t("Modified")}</TableHead>
                <TableHead className="w-24 text-right">{t("Actions")}</TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {entries.length === 0 && (
                <TableRow>
                  <TableCell colSpan={4} className="text-muted-foreground py-10 text-center text-sm">
                    {loading ? t("Loading…") : t("Empty directory")}
                  </TableCell>
                </TableRow>
              )}
              {entries.map((e) => (
                <TableRow key={e.path}>
                  <TableCell>
                    <button
                      type="button"
                      onClick={() => (e.dir ? navigateTo(e.path) : openFile(e))}
                      className="flex items-center gap-2 text-left hover:underline"
                    >
                      {e.dir ? (
                        <FolderIcon className="size-4 shrink-0 text-blue-500" />
                      ) : (
                        <FileIcon className="text-muted-foreground size-4 shrink-0" />
                      )}
                      <span className="truncate font-mono text-sm">{e.name}</span>
                    </button>
                  </TableCell>
                  <TableCell className="text-muted-foreground text-right font-mono text-xs">
                    {e.dir ? "—" : formatBytes(e.size)}
                  </TableCell>
                  <TableCell className="text-muted-foreground text-xs">
                    {formatShortDateTime(e.mtime, { year: true, seconds: false })}
                  </TableCell>
                  <TableCell>
                    <div className="flex items-center justify-end gap-1">
                      {!e.dir && (
                        <Button
                          variant="ghost"
                          size="icon"
                          className="size-7"
                          title={t("Download")}
                          onClick={() =>
                            api
                              .workspaceDownload(e.path, taskId || undefined)
                              .catch((err) =>
                                toast.error(t("Download failed: {error}", { error: (err as Error).message })),
                              )
                          }
                        >
                          <DownloadIcon className="size-3.5" />
                        </Button>
                      )}
                      <Button
                        variant="ghost"
                        size="icon"
                        className="text-destructive size-7"
                        title={t("Delete")}
                        onClick={() => del(e)}
                      >
                        <Trash2Icon className="size-3.5" />
                      </Button>
                    </div>
                  </TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        </CardContent>
      </Card>

      {/* File view / edit */}
      <Sheet open={edit !== null} onOpenChange={(o) => !o && dispatch({ type: "editorClosed" })}>
        <SheetContent side="right" className="flex w-full flex-col gap-0 p-0 data-[side=right]:sm:max-w-2xl">
          {edit && (
            <>
              <SheetHeader className="border-b p-4">
                <SheetTitle className="flex items-center gap-2 truncate font-mono text-sm">
                  <FileIcon className="size-4 shrink-0" />
                  <span className="truncate" title={edit.file.path}>
                    {edit.file.path}
                  </span>
                </SheetTitle>
                <span className="text-muted-foreground text-xs">{formatBytes(edit.file.size)}</span>
              </SheetHeader>

              {view === "image" && (
                <WorkspaceImagePreview
                  key={edit.file.path}
                  path={edit.file.path}
                  size={edit.file.size}
                  type={workspaceImageType(edit.file.path) ?? ""}
                  taskId={taskId}
                />
              )}
              {view === "tail" && (
                <WorkspaceTailPreview
                  key={edit.file.path}
                  path={edit.file.path}
                  size={edit.file.size}
                  taskId={taskId}
                />
              )}
              {view === "none" && (
                <WorkspaceNoPreview
                  path={edit.file.path}
                  taskId={taskId}
                  message={t("Binary file; online preview/editing is not supported.")}
                />
              )}
              {view === "text" && (
                <>
                  <Tabs
                    value={edit.mode}
                    onValueChange={(mode) => dispatch({ type: "editorModeChanged", mode: mode as WorkspaceEditorMode })}
                    className="min-h-0 flex-1 gap-0"
                  >
                    <div className="border-b px-3 py-2">
                      <TabsList>
                        <TabsTrigger value="preview">
                          <EyeIcon /> {t("Preview")}
                        </TabsTrigger>
                        <TabsTrigger value="edit">
                          <PencilIcon /> {t("Edit")}
                        </TabsTrigger>
                      </TabsList>
                    </div>
                    <TabsContent value="preview" className="flex min-h-0 flex-col">
                      <WorkspaceTextPreview content={edit.content} kind={workspacePreviewKind(edit.file.path)} />
                    </TabsContent>
                    <TabsContent value="edit" className="min-h-0 p-3">
                      <Textarea
                        value={edit.content}
                        onChange={(ev) => dispatch({ type: "editorContentChanged", content: ev.target.value })}
                        spellCheck={false}
                        className="h-full min-h-[50vh] resize-none font-mono text-xs leading-relaxed"
                      />
                    </TabsContent>
                  </Tabs>
                  <SheetFooter className="flex-row items-center justify-between border-t p-3">
                    <span className="text-muted-foreground text-xs">
                      {edit.dirty ? t("Unsaved changes") : t("In sync")}
                    </span>
                    <div className="flex gap-2">
                      <Button
                        variant="outline"
                        onClick={() => api.workspaceDownload(edit.file.path, taskId || undefined)}
                      >
                        <DownloadIcon /> {t("Download")}
                      </Button>
                      <Button onClick={saveFile} disabled={!edit.dirty || edit.saving}>
                        <SaveIcon /> {edit.saving ? t("Saving…") : t("Save")}
                      </Button>
                    </div>
                  </SheetFooter>
                </>
              )}
            </>
          )}
        </SheetContent>
      </Sheet>

      {/* New folder */}
      <Dialog open={mkdir.open} onOpenChange={(open) => dispatch({ type: "mkdirOpenChanged", open })}>
        <DialogContent className="sm:max-w-sm">
          <DialogHeader>
            <DialogTitle>{t("New folder")}</DialogTitle>
          </DialogHeader>
          <Input
            autoFocus
            value={mkdir.name}
            onChange={(e) => dispatch({ type: "mkdirNameChanged", name: e.target.value })}
            onKeyDown={(e) => e.key === "Enter" && doMkdir()}
            placeholder={t("Folder name")}
          />
          <DialogFooter>
            <Button variant="outline" onClick={() => dispatch({ type: "mkdirOpenChanged", open: false })}>
              {t("Cancel")}
            </Button>
            <Button onClick={doMkdir} disabled={!mkdir.name.trim()}>
              {t("Create")}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {/* Commit */}
      <Dialog
        open={commitOpen}
        onOpenChange={(open) => {
          setCommitOpen(open);
          if (!open) setCommitMessage("");
        }}
      >
        <DialogContent className="sm:max-w-md">
          <DialogHeader>
            <DialogTitle>{t("Commit task checkout")}</DialogTitle>
          </DialogHeader>
          <Textarea
            autoFocus
            value={commitMessage}
            onChange={(e) => setCommitMessage(e.target.value)}
            placeholder={t("Commit message")}
            spellCheck={false}
            className="min-h-24 font-mono text-xs"
          />
          <DialogFooter>
            <Button variant="outline" onClick={() => setCommitOpen(false)}>
              {t("Cancel")}
            </Button>
            <Button onClick={doCommit} disabled={!commitMessage.trim() || committing}>
              <GitCommitIcon /> {committing ? t("Committing…") : t("Commit")}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </div>
  );
}
