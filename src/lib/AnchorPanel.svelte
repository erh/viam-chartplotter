<script lang="ts">
  // Anchor alarm card: drop the anchor (at the boat or at a point picked on
  // the chart), set the radius, and clear it. The alarm itself runs on the
  // boat (anchor_alarm.go), so it keeps watching with this page closed.
  import { onDestroy, untrack } from "svelte";
  import { feetToMetres, metresToFeet, type AnchorStatus } from "./anchorAlarm";

  interface Props {
    status: AnchorStatus | null;
    send: (cmd: Record<string, any>) => Promise<void>;
    onRequestPick: (handler: (p: { lat: number; lng: number }) => void) => void;
    onCancelPick: () => void;
    onClose: () => void;
  }

  let { status, send, onRequestPick, onCancelPick, onClose }: Props = $props();

  let radiusFt = $state(150);
  let picking = $state(false);
  let busy = $state(false);
  let error = $state<string | null>(null);

  const anchor = $derived(status?.anchor ?? null);
  // Follow the boat's radius when it changes (another device may have set it),
  // without overwriting what is being typed on every poll.
  const savedRadiusFt = $derived(anchor ? metresToFeet(anchor.radiusM) : null);
  $effect(() => {
    const ft = savedRadiusFt;
    if (ft != null) untrack(() => (radiusFt = ft));
  });

  async function run(cmd: Record<string, any>) {
    busy = true;
    try {
      await send(cmd);
      error = null;
    } catch (e) {
      error = e instanceof Error ? e.message : String(e);
    } finally {
      busy = false;
    }
  }

  function setAnchor(p?: { lat: number; lng: number }) {
    const at = p ? { latitude: p.lat, longitude: p.lng } : {};
    return run({ set_anchor: { ...at, radius_m: feetToMetres(radiusFt) } });
  }

  function togglePick() {
    picking = !picking;
    if (!picking) {
      onCancelPick();
      return;
    }
    onRequestPick((p) => {
      picking = false;
      setAnchor(p);
    });
  }

  onDestroy(() => {
    if (picking) onCancelPick();
  });
</script>

<div class="p-2.5 text-white text-sm flex flex-col gap-2" role="group" aria-label="Anchor alarm">
  <div class="flex items-center justify-between">
    <span class="font-semibold">Anchor alarm</span>
    <button
      class="text-xl leading-none text-gray-300 hover:text-white"
      onclick={onClose}
      aria-label="Close anchor alarm">×</button
    >
  </div>

  {#if !status}
    <div class="text-gray-400">Can't read the anchor alarm.</div>
  {:else}
    {#if anchor}
      <div class={status.alarm ? "text-red-400 font-semibold" : "text-green-400"}>
        {#if status.reason === "no_gps"}
          No GPS position
        {:else if status.alarm}
          Dragging: outside the circle
        {:else}
          Watching
        {/if}
      </div>
      {#if status.distanceM != null}
        <div class="tabular-nums">
          {metresToFeet(status.distanceM)} ft from anchor
          <span class="text-gray-400">
            (furthest {metresToFeet(status.maxDistanceM ?? status.distanceM)} ft)
          </span>
        </div>
      {/if}
    {:else}
      <div class="text-gray-400">Not set.</div>
    {/if}

    <form
      class="flex items-center gap-2"
      onsubmit={(e) => {
        e.preventDefault();
        if (anchor) run({ set_radius: feetToMetres(radiusFt) });
      }}
    >
      <label class="flex items-center gap-2">
        Radius
        <input
          type="number"
          min="20"
          max="6500"
          class="w-20 px-1 rounded bg-gray-800 border border-gray-600"
          bind:value={radiusFt}
        />
        ft
      </label>
      {#if anchor && radiusFt !== savedRadiusFt}
        <button class="btn" type="submit" disabled={busy || !radiusFt}>Save</button>
      {/if}
    </form>

    <div class="flex flex-wrap gap-2">
      {#if !anchor}
        <button class="btn" onclick={() => setAnchor()} disabled={busy || !radiusFt}>
          Anchor is here
        </button>
      {/if}
      <button class="btn" class:picking onclick={togglePick} disabled={busy || !radiusFt}>
        {picking ? "Click the chart…" : anchor ? "Move anchor" : "Pick on chart"}
      </button>
      {#if anchor}
        <button class="btn" onclick={() => run({ clear_anchor: true })} disabled={busy}>
          Turn off
        </button>
      {/if}
    </div>
  {/if}

  {#if error}
    <div class="text-xs text-red-300 break-words">{error}</div>
  {/if}
</div>

<style>
  .btn {
    padding: 4px 10px;
    border: 1px solid #555;
    border-radius: 4px;
    background: #2a2a2a;
  }
  .btn:hover:not(:disabled) {
    background: #383838;
  }
  .btn:disabled {
    opacity: 0.5;
  }
  .btn.picking {
    background: #2563eb;
    border-color: #1d4ed8;
  }
</style>
