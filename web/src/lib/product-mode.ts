"use client";

import { useEffect, useState } from "react";

export type ProductMode = "code" | "pentest";

let cached: ProductMode | null = null;
let pending: Promise<ProductMode> | null = null;

function fetchMode(): Promise<ProductMode> {
  pending ??= fetch("/api/product")
    .then((r) => (r.ok ? r.json() : { mode: "code" }))
    .then((d): ProductMode => (d?.mode === "pentest" ? "pentest" : "code"))
    .catch((): ProductMode => "code")
    .then((m) => {
      cached = m;
      return m;
    });
  return pending;
}

// useProductMode returns the deployment's product pack ("code" until the one-shot
// request resolves). Code is the safe default: it never flashes pentest surfaces.
export function useProductMode(): ProductMode {
  const [mode, setMode] = useState<ProductMode>(cached ?? "code");
  useEffect(() => {
    if (cached) {
      setMode(cached);
      return;
    }
    let alive = true;
    void fetchMode().then((m) => {
      if (alive) setMode(m);
    });
    return () => {
      alive = false;
    };
  }, []);
  return mode;
}
