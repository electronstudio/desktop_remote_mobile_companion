# PipeWire optimisation plan

This document records optimisation work deferred from the virtual-monitor latency investigation. OPT-2 (reusing input-frame allocations) is implemented separately. Workload/quality-reduction knobs previously discussed as OPT-4 are intentionally out of scope.

Optimisations should be evaluated in this order: measure first, make the small VAAPI pipeline experiment, correct RTP timing if measurements implicate it, and only then undertake DMA-BUF integration. Each stage should be compared against both a physical monitor and a virtual monitor using the same resolution, frame rate, encoder and client.

## OPT-1: End-to-end latency instrumentation

### Goal

Determine where latency is actually introduced before changing the pipeline: capture/delivery, queueing, copying, filtering, encoding, networking, or browser playout.

### Server work

- Add opt-in timing diagnostics (for example through `INARA_PW_DEBUG`) without per-frame logging in normal operation.
- Preserve the PipeWire capture timestamp from `SPA_META_Header` when available, and a monotonic dequeue timestamp for frames without one.
- Measure:
  - producer timestamp to PipeWire dequeue;
  - time spent waiting in the latest-frame queue;
  - shared-memory-to-AVFrame copy time;
  - filter-graph conversion/upload time;
  - encoder `SendFrame` to `ReceivePacket` time;
  - `TrackLocalStaticSample.WriteSample` time.
- Count raw frames replaced in the latest-frame queue separately from malformed chunks dropped during validation.
- Report periodic aggregates (count, mean, maximum, and a small percentile summary) rather than logging every frame.

### Browser work

Add an opt-in statistics snapshot based on `RTCPeerConnection.getStats()` for the inbound video track and selected candidate pair:

- frames per second and frames dropped;
- packets lost and jitter;
- jitter-buffer delay and emitted count;
- freeze count and total freeze duration;
- current round-trip time.

A console/log-panel snapshot is sufficient initially; a permanent telemetry UI is not required.

### Validation

- Compare physical and virtual sources on the same network with matching VAAPI settings.
- Repeat with libx264 to distinguish encode cost from bandwidth and playout effects.
- Record baseline figures before OPT-3/5/6 and use the same workload for their acceptance tests.

## OPT-3: Move VAAPI colour conversion onto the GPU

### Current path

For shared-memory PipeWire frames targeting VAAPI, the filter graph currently performs CPU conversion to NV12 and then uploads the reduced-size NV12 image:

```text
PipeWire BGRx/RGBx -> CPU format=nv12 -> hwupload -> h264_vaapi
```

### Experiment

Benchmark uploading the packed RGB image and using `scale_vaapi` for conversion:

```text
PipeWire BGRx/RGBx -> hwupload -> scale_vaapi=format=nv12 -> h264_vaapi
```

This trades a larger GPU upload for substantially less CPU work. Integrated and discrete GPUs may prefer different paths.

### Implementation notes

- Check the VAAPI driver's accepted input formats before choosing the graph. Keep the current CPU-NV12 graph as a fail-open fallback for unsupported formats, upload errors, and driver-specific failures.
- Apply the same comparison when `--video-width` is set: GPU conversion should combine `scale_vaapi` sizing and NV12 output instead of performing an additional CPU scale.
- Avoid introducing a permanent encoder-specific setting unless measurements show that both paths must be selectable. Prefer capability checks and benchmarks to guide the default.
- Keep this experiment independent of DMA-BUF support; it applies to the existing shared-memory path.

### Validation

Measure conversion-plus-upload CPU time, end-to-end latency, frame rate, and power/GPU load. Check RGB ordering, full-range/limited-range handling, letterboxing, scaled output, and physical as well as virtual sources. Reject the experiment if the larger upload negates the CPU saving on the target hardware.

## OPT-5: Use capture timestamps for RTP pacing

### Goal

Prevent variable queueing and encoding time from being mistaken for variation in capture time, which can produce less accurate RTP timestamps and unnecessary receiver jitter-buffer growth.

### Implementation notes

- Read `struct spa_meta_header` from PipeWire buffers and retain its `pts` in `inara_pw_raw_frame`.
- Expose that timestamp through `pipewire_cgo_linux.go` with a validity flag; retain a monotonic receive timestamp as fallback metadata, not as a pretend producer timestamp.
- Derive inter-sample durations from successive capture timestamps where they are present and monotonic. Include the real capture-time gap when the latest-frame queue discards intermediate frames.
- Define and test fallback behavior for missing metadata, duplicate or decreasing timestamps, the first frame, clock discontinuities, and long damage-driven idle periods. Preserve an intentional upper-bound policy for idle gaps rather than allowing a multi-second timestamp jump to stall playback.
- Review the sequential FFmpeg frame PTS separately from RTP sample durations. Do not assume changing one automatically fixes the other.
- Keep the existing H.264 packet order and zero-B-frame configuration.

### Validation

Inject synthetic timestamp sequences for normal cadence, jitter, dropped raw frames, long idle periods, reset/discontinuity cases, and missing headers. On the browser, compare jitter-buffer delay, freezes, decode timing and effective end-to-end latency against OPT-1's baseline. Revert if more accurate capture timing causes browser playout stalls.

## OPT-6: DMA-BUF capture with GPU-only VAAPI frames

### Goal

Eliminate the shared-memory copy and CPU colour conversion for the VAAPI path:

```text
Mutter DMA-BUF -> VAAPI/GPU conversion -> h264_vaapi -> WebRTC
```

### Implementation notes

- Extend PipeWire format/buffer negotiation to describe accepted DMA-BUF formats and modifiers while retaining the existing RGB shared-memory negotiation as fallback. Do not assume that unrestricted buffer negotiation will choose DMA-BUF.
- Handle multi-plane layouts, per-plane file descriptors, offsets, strides and modifiers correctly. Close every owned fd on all success, error and teardown paths.
- Respect acquire/release synchronization metadata where provided. A dequeued buffer must not be read or returned before the corresponding synchronization contract is satisfied.
- Convert imported DMA-BUFs into FFmpeg hardware frames (for example through an `AVDRMFrameDescriptor` and a suitable hardware frames context) so the existing filter/encoder axis can process them without an intermediate CPU frame.
- Retain shared-memory capture for libx264 and for systems where DMA-BUF negotiation/import fails. Downloading DMA-BUFs solely to feed libx264 is not an initial goal.
- Preserve bounded latest-frame behavior and two-phase teardown; buffer destruction and portal shutdown must not leave FFmpeg or the encoder referencing dead gpu memory.
- Keep a shared-memory escape path available during development and fall back without disabling trackpad/tablet input.

### Validation

Test monitor and virtual sources, each supported Packed RGB format/modifier family, stream renegotiation, disconnects during active frames, encoder failure, and repeated connect/disconnect cycles. Compare CPU usage, copy count, capture-to-encoded latency, dropped-frame counts and GPU load with OPT-1's shared-memory baseline.
