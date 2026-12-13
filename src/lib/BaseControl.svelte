<script lang="ts">
  // Base steering card: drive the machine's base component with setPower.
  //
  // Every direction is press-and-hold. While anything is held the command is
  // re-sent every REPEAT_MS, and letting go sends Stop. Stop is also sent when
  // the card closes, the window loses focus or the tab is hidden, so the base
  // never keeps running on a key-up or pointer-up the page didn't see.
  //
  // The base client is read through a getter (the robot client is assigned
  // asynchronously and isn't a reactive prop), like RoutesPanel's nav API.
  import { onDestroy, onMount } from "svelte";
  import type { BaseClient } from "@viamrobotics/sdk";
  import { isStopped, STEER_KEYS, steerPower, type SteerDir } from "./baseSteer";

  interface Props {
    name: string;
    getBase: () => BaseClient | null;
    onClose?: () => void;
  }

  let { name, getBase, onClose }: Props = $props();

  const REPEAT_MS = 250;

  let powerPct = $state(30);
  // Directions held by pointer and by keyboard, kept apart so releasing the
  // mouse doesn't cancel a key that is still down (or the other way round).
  let pointerHeld = $state<Set<SteerDir>>(new Set());
  let keyHeld = $state<Set<SteerDir>>(new Set());
  let error = $state<string | null>(null);
  let moving = $state(false);

  let held = $derived(new Set<SteerDir>([...pointerHeld, ...keyHeld]));

  let repeatTimer: ReturnType<typeof setInterval> | null = null;

  async function send() {
    const base = getBase();
    if (!base) {
      error = "Not connected to the base.";
      return;
    }
    const cmd = steerPower(held, powerPct / 100);
    try {
      if (isStopped(cmd)) {
        await base.stop();
        moving = false;
      } else {
        await base.setPower({ x: 0, y: cmd.linearY, z: 0 }, { x: 0, y: 0, z: cmd.angularZ });
        moving = true;
      }
      error = null;
    } catch (e) {
      error = e instanceof Error ? e.message : String(e);
    }
  }

  // Send now, and keep re-sending while anything is held.
  function update() {
    send();
    if (held.size > 0) {
      if (!repeatTimer) repeatTimer = setInterval(send, REPEAT_MS);
    } else if (repeatTimer) {
      clearInterval(repeatTimer);
      repeatTimer = null;
    }
  }

  function stopAll() {
    pointerHeld = new Set();
    keyHeld = new Set();
    update();
  }

  function pressPointer(dir: SteerDir, e: PointerEvent) {
    // Keep receiving this pointer's events even if it slides off the button,
    // so the release always arrives.
    (e.currentTarget as HTMLElement).setPointerCapture?.(e.pointerId);
    pointerHeld = new Set([...pointerHeld, dir]);
    update();
  }

  function releasePointer(dir: SteerDir) {
    if (!pointerHeld.has(dir)) return;
    const next = new Set(pointerHeld);
    next.delete(dir);
    pointerHeld = next;
    update();
  }

  function isTyping(t: EventTarget | null): boolean {
    const el = t as HTMLElement | null;
    if (!el) return false;
    const tag = el.tagName;
    return (
      el.isContentEditable ||
      tag === "TEXTAREA" ||
      tag === "SELECT" ||
      (tag === "INPUT" && (el as HTMLInputElement).type !== "range")
    );
  }

  function onKeyDown(e: KeyboardEvent) {
    if (e.key === " " || e.key === "Escape") {
      if (isTyping(e.target)) return;
      e.preventDefault();
      stopAll();
      return;
    }
    const dir = STEER_KEYS[e.key];
    if (!dir || isTyping(e.target) || e.metaKey || e.ctrlKey || e.altKey) return;
    e.preventDefault(); // arrows would otherwise pan the map
    if (keyHeld.has(dir)) return; // auto-repeat: the timer already re-sends
    keyHeld = new Set([...keyHeld, dir]);
    update();
  }

  function onKeyUp(e: KeyboardEvent) {
    const dir = STEER_KEYS[e.key];
    if (!dir || !keyHeld.has(dir)) return;
    const next = new Set(keyHeld);
    next.delete(dir);
    keyHeld = next;
    update();
  }

  function onVisibility() {
    if (document.hidden) stopAll();
  }

  onMount(() => {
    // Capture phase so the map's own arrow-key panning doesn't see them first.
    window.addEventListener("keydown", onKeyDown, true);
    window.addEventListener("keyup", onKeyUp, true);
    window.addEventListener("blur", stopAll);
    document.addEventListener("visibilitychange", onVisibility);
  });

  onDestroy(() => {
    window.removeEventListener("keydown", onKeyDown, true);
    window.removeEventListener("keyup", onKeyUp, true);
    window.removeEventListener("blur", stopAll);
    document.removeEventListener("visibilitychange", onVisibility);
    if (repeatTimer) clearInterval(repeatTimer);
    repeatTimer = null;
    // Always leave the base stopped when the card goes away.
    getBase()
      ?.stop()
      .catch(() => {});
  });

  // While a direction is held, a power change takes effect right away.
  function onPowerInput() {
    if (held.size > 0) send();
  }
</script>

{#snippet arrow(dir: SteerDir, label: string, path: string)}
  <button
    class="pad-btn pad-{dir}"
    class:held={held.has(dir)}
    aria-label={label}
    onpointerdown={(e) => pressPointer(dir, e)}
    onpointerup={() => releasePointer(dir)}
    onpointercancel={() => releasePointer(dir)}
    onlostpointercapture={() => releasePointer(dir)}
    oncontextmenu={(e) => e.preventDefault()}
  >
    <svg width="22" height="22" viewBox="0 0 24 24" fill="currentColor" aria-hidden="true">
      <path d={path} />
    </svg>
  </button>
{/snippet}

<div class="base-card" role="group" aria-label="Base control">
  <div class="base-head">
    <span class="base-title">Steer <span class="base-name">{name}</span></span>
    <button class="base-close" onclick={() => onClose?.()} aria-label="Close base control">×</button
    >
  </div>

  <div class="pad">
    {@render arrow("forward", "Forward", "M12 4 4 16h16z")}
    {@render arrow("left", "Turn left", "M4 12 16 4v16z")}
    <button class="pad-btn pad-stop" class:moving onclick={stopAll} aria-label="Stop">
      STOP
    </button>
    {@render arrow("right", "Turn right", "M20 12 8 4v16z")}
    {@render arrow("reverse", "Reverse", "M12 20 4 8h16z")}
  </div>

  <label class="power">
    <span>Power</span>
    <input type="range" min="5" max="100" step="5" bind:value={powerPct} oninput={onPowerInput} />
    <span class="power-val">{powerPct}%</span>
  </label>

  <div class="hint">Hold to move · arrows/WASD · Space stops</div>

  {#if error}
    <div class="base-error">{error}</div>
  {/if}
</div>

<style>
  .base-card {
    color: white;
    padding: 8px 10px 10px;
    user-select: none;
    -webkit-user-select: none;
  }
  .base-head {
    display: flex;
    align-items: center;
    justify-content: space-between;
    margin-bottom: 8px;
  }
  .base-title {
    font-weight: 600;
    font-size: 14px;
  }
  .base-name {
    font-weight: 400;
    color: #bbb;
    margin-left: 4px;
  }
  .base-close {
    background: none;
    border: none;
    color: #ccc;
    font-size: 20px;
    line-height: 1;
    cursor: pointer;
    padding: 0 2px;
  }
  .base-close:hover {
    color: white;
  }
  .pad {
    display: grid;
    grid-template-columns: repeat(3, 56px);
    grid-template-rows: repeat(3, 56px);
    gap: 6px;
    justify-content: center;
    touch-action: none;
  }
  .pad-btn {
    border: 1px solid #555;
    border-radius: 8px;
    background: #2a2a2a;
    color: #eee;
    cursor: pointer;
    display: flex;
    align-items: center;
    justify-content: center;
    touch-action: none;
  }
  .pad-btn:hover {
    background: #383838;
  }
  .pad-btn.held {
    background: #2563eb;
    border-color: #1d4ed8;
    color: white;
  }
  .pad-forward {
    grid-column: 2;
    grid-row: 1;
  }
  .pad-left {
    grid-column: 1;
    grid-row: 2;
  }
  .pad-stop {
    grid-column: 2;
    grid-row: 2;
    background: #7f1d1d;
    border-color: #991b1b;
    font-weight: 700;
    font-size: 12px;
    letter-spacing: 0.5px;
  }
  .pad-stop:hover {
    background: #991b1b;
  }
  .pad-stop.moving {
    background: #dc2626;
  }
  .pad-right {
    grid-column: 3;
    grid-row: 2;
  }
  .pad-reverse {
    grid-column: 2;
    grid-row: 3;
  }
  .power {
    display: flex;
    align-items: center;
    gap: 8px;
    margin-top: 10px;
    font-size: 13px;
  }
  .power input {
    flex: 1;
  }
  .power-val {
    width: 3em;
    text-align: right;
    font-variant-numeric: tabular-nums;
  }
  .hint {
    margin-top: 6px;
    font-size: 11px;
    color: #999;
    text-align: center;
  }
  .base-error {
    margin-top: 6px;
    font-size: 12px;
    color: #fca5a5;
    word-break: break-word;
  }
</style>
