// Pure logic for the base steering card (BaseControl.svelte): which
// directions are held, and the setPower command they add up to.

export type SteerDir = "forward" | "reverse" | "left" | "right";

/** Keyboard keys that steer while the card is open (arrows and WASD). */
export const STEER_KEYS: Record<string, SteerDir> = {
  ArrowUp: "forward",
  ArrowDown: "reverse",
  ArrowLeft: "left",
  ArrowRight: "right",
  w: "forward",
  s: "reverse",
  a: "left",
  d: "right",
  W: "forward",
  S: "reverse",
  A: "left",
  D: "right",
};

/** The power command for a set of held directions.
 *
 *  `power` is a fraction 0–1 and is clamped. Opposite directions cancel.
 *  Linear is +Y (forward); angular is +Z, which in Viam's right-handed frame
 *  is counter-clockwise seen from above, i.e. a turn to the left. */
export function steerPower(
  held: Iterable<SteerDir>,
  power: number
): { linearY: number; angularZ: number } {
  const p = Math.min(1, Math.max(0, Number.isFinite(power) ? power : 0));
  const h = new Set(held);
  const lin = (h.has("forward") ? 1 : 0) - (h.has("reverse") ? 1 : 0);
  const ang = (h.has("left") ? 1 : 0) - (h.has("right") ? 1 : 0);
  // `+ 0` turns a -0 into 0 so callers can compare against 0 plainly.
  return { linearY: lin * p + 0, angularZ: ang * p + 0 };
}

/** True when the command is a full stop (nothing held, or all cancelled). */
export function isStopped(cmd: { linearY: number; angularZ: number }): boolean {
  return cmd.linearY === 0 && cmd.angularZ === 0;
}
