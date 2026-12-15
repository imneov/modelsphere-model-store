import assert from "node:assert/strict";
import test from "node:test";
import {
  describeNodeAgentIssue,
  formatEta,
  formatSpeed,
  hasNodeGPU,
  isNodeAgentHealthy,
  pickPreferredNode,
  suggestRepoSubdir,
  updateTransferSample,
} from "../src/api.ts";

test("pickPreferredNode never selects unhealthy agent nodes and prefers GPU + free disk", () => {
  const brokenGpu = {
    name: "h800-36",
    ready: true,
    nodeReady: true,
    agentReady: false,
    agentStatus: "ImagePullBackOff",
    agentMessage: "Back-off pulling image",
    gpuProduct: "NVIDIA-H800",
    gpuCount: "8",
    modelDirs: ["/data/model"],
    disks: [{ path: "/data/model", totalBytes: 5_000, availableBytes: 4_000 }],
    readyCount: 0,
  };
  const healthyCpu = {
    name: "cpu-16",
    ready: true,
    nodeReady: true,
    agentReady: true,
    agentStatus: "Ready",
    modelDirs: ["/data/model"],
    disks: [{ path: "/data/model", totalBytes: 5_000, availableBytes: 4_500 }],
    readyCount: 1,
  };
  const healthyGpuSmall = {
    name: "h800-01",
    ready: true,
    nodeReady: true,
    agentReady: true,
    agentStatus: "Ready",
    gpuProduct: "NVIDIA-H800",
    gpuCount: "8",
    modelDirs: ["/data/model"],
    disks: [{ path: "/data/model", totalBytes: 5_000, availableBytes: 1_000 }],
    readyCount: 2,
  };
  const healthyGpuBig = {
    name: "h800-02",
    ready: true,
    nodeReady: true,
    agentReady: true,
    agentStatus: "Ready",
    gpuProduct: "NVIDIA-H800",
    gpuCount: "8",
    modelDirs: ["/data/model"],
    disks: [{ path: "/data/model", totalBytes: 5_000, availableBytes: 3_000 }],
    readyCount: 0,
  };

  assert.equal(isNodeAgentHealthy(brokenGpu), false);
  assert.equal(hasNodeGPU(healthyCpu), false);
  assert.equal(hasNodeGPU(healthyGpuBig), true);
  assert.match(describeNodeAgentIssue(brokenGpu) ?? "", /ImagePullBackOff/);

  // Only broken GPU + healthy CPU -> chooses healthy CPU, never broken GPU.
  assert.equal(pickPreferredNode([brokenGpu, healthyCpu]), "cpu-16");
  // All unhealthy -> returns empty string.
  assert.equal(pickPreferredNode([brokenGpu]), "");
  // Healthy GPUs beat CPU, larger free disk wins.
  assert.equal(pickPreferredNode([brokenGpu, healthyCpu, healthyGpuSmall, healthyGpuBig]), "h800-02");
});

test("suggestRepoSubdir preserves <org>/<repo> convention for hub models", () => {
  assert.equal(suggestRepoSubdir("Qwen/Qwen3.6-35B-A3B"), "Qwen/Qwen3.6-35B-A3B");
  assert.equal(suggestRepoSubdir("/Qwen/Qwen3.6-35B-A3B/"), "Qwen/Qwen3.6-35B-A3B");
  assert.equal(suggestRepoSubdir("single-model"), "single-model");
  assert.equal(suggestRepoSubdir(""), "");
});

test("updateTransferSample, formatSpeed, and formatEta compute smoothed speed and remaining time", () => {
  const t0 = 1_000_000;
  const s0 = updateTransferSample(undefined, 100 * 1024 * 1024, t0);
  assert.equal(s0.speedBps, undefined);

  // +50 MiB in 5s => 10 MiB/s
  const s1 = updateTransferSample(s0, 150 * 1024 * 1024, t0 + 5_000);
  assert.equal(Math.round((s1.speedBps ?? 0) / (1024 * 1024)), 10);
  assert.equal(formatSpeed(s1.speedBps), "10.00 MiB/s");
  assert.equal(formatEta(150 * 1024 * 1024, 650 * 1024 * 1024, s1.speedBps), "约 50 秒");
  assert.equal(formatEta(650 * 1024 * 1024, 650 * 1024 * 1024, s1.speedBps), "即将完成");

  // Unchanged bytes within 10s preserves previous speed, after 16s decays to 0
  const sHold = updateTransferSample(s1, 150 * 1024 * 1024, t0 + 10_000);
  assert.equal(sHold.speedBps, s1.speedBps);
  const sDecay = updateTransferSample(sHold, 150 * 1024 * 1024, t0 + 22_000);
  assert.equal(sDecay.speedBps, 0);
});
