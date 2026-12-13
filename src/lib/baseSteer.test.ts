import { describe, expect, it } from "vitest";
import { isStopped, STEER_KEYS, steerPower } from "./baseSteer";

describe("steerPower", () => {
  it("is a stop when nothing is held", () => {
    const c = steerPower([], 0.5);
    expect(c).toEqual({ linearY: 0, angularZ: 0 });
    expect(isStopped(c)).toBe(true);
  });

  it("drives forward and reverse on linear Y", () => {
    expect(steerPower(["forward"], 0.4)).toEqual({ linearY: 0.4, angularZ: 0 });
    expect(steerPower(["reverse"], 0.4)).toEqual({ linearY: -0.4, angularZ: 0 });
  });

  it("turns left on +Z and right on -Z", () => {
    expect(steerPower(["left"], 0.3)).toEqual({ linearY: 0, angularZ: 0.3 });
    expect(steerPower(["right"], 0.3)).toEqual({ linearY: 0, angularZ: -0.3 });
  });

  it("combines forward with a turn", () => {
    expect(steerPower(["forward", "right"], 0.5)).toEqual({ linearY: 0.5, angularZ: -0.5 });
  });

  it("cancels opposite directions", () => {
    const c = steerPower(["forward", "reverse", "left", "right"], 1);
    expect(isStopped(c)).toBe(true);
  });

  it("clamps power to 0..1", () => {
    expect(steerPower(["forward"], 2).linearY).toBe(1);
    expect(steerPower(["forward"], -1).linearY).toBe(0);
    expect(steerPower(["forward"], NaN).linearY).toBe(0);
  });
});

describe("STEER_KEYS", () => {
  it("maps arrows and WASD", () => {
    expect(STEER_KEYS.ArrowUp).toBe("forward");
    expect(STEER_KEYS.a).toBe("left");
    expect(STEER_KEYS.D).toBe("right");
    expect(STEER_KEYS.x).toBeUndefined();
  });
});
