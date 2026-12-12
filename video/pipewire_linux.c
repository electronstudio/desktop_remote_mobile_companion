// C bridge to libpipewire for the "pipewire" video source. See
// pipewire_linux.h for the API contract. The structure follows the PipeWire
// video capture examples (and the wlrobs plugin): a pw_thread_loop runs the
// PipeWire protocol on its own thread. Each process callback makes the one
// required pixel copy into an AVBufferPool entry and immediately returns the
// producer buffer before queuing the owned frame. The consumer attaches the
// pooled reference to an AVFrame; no PipeWire mapping is retained across a
// buffer-removal or format-renegotiation event.

#include "pipewire_linux.h"

#include <errno.h>
#include <limits.h>
#include <pthread.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <time.h>
#include <unistd.h>

#include <libavutil/buffer.h>
#include <pipewire/pipewire.h>
#include <spa/param/video/format-utils.h>
#include <spa/pod/builder.h>

struct inara_pw_raw_frame {
	AVBufferRef *pixels; // owned copy; independent of PipeWire buffer lifetime
	int32_t stride;
	uint32_t width, height;
	enum inara_pw_format format;
};

// Keep at most one frame waiting behind the frame currently being encoded.
// Holding several buffers adds capture latency and backpressures Mutter's
// virtual-monitor frame clock; replace the pending frame instead.
#define INARA_PW_QUEUE_CAPACITY 1

struct inara_pw {
	struct pw_thread_loop *loop;
	struct pw_context *context;
	struct pw_core *core;
	struct pw_stream *stream;
	struct spa_hook stream_listener;

	// Negotiated raw video format; set by the param_changed event (which,
	// like process, runs on the thread-loop thread). Read only on that
	// thread and (via the negotiated_* getters) after open succeeded, when
	// negotiation is guaranteed to have happened; protected by qmutex for
	// those cross-thread reads.
	struct spa_video_info_raw info;
	enum inara_pw_format fmt;
	bool have_format;

	// Pixel backing-store pool. AVBufferRef counting allows the consumer and
	// filter graph to retain entries independently of this handle.
	AVBufferPool *pool;
	uint32_t pool_width, pool_height;
	int pool_bpp;
	int pool_linesize;

	// Latest-frame queue: the process event pushes, inara_pw_read_raw pops.
	// When the slot is occupied, the older pending frame's owned reference is
	// dropped: a slow consumer gets the newest pixels without accumulating
	// latency. Producer buffers were already returned in on_process.
	pthread_mutex_t qmutex;
	pthread_cond_t qcond;
	inara_pw_raw_frame *queue[INARA_PW_QUEUE_CAPACITY];
	int qhead, qtail, qcount;
	char *error; // strdup'd stream error; set once
	bool stopping;
};

static void queue_push_locked(inara_pw *pw, inara_pw_raw_frame *f)
{
	if (pw->qcount == (int)(sizeof(pw->queue) / sizeof(pw->queue[0]))) {
		// Full: drop the older pending frame's owned pixel reference.
		inara_pw_raw_frame *old = pw->queue[pw->qhead];
		inara_pw_raw_frame_release(pw, old);
		pw->qhead = (pw->qhead + 1) % INARA_PW_QUEUE_CAPACITY;
		pw->qcount--;
	}
	pw->queue[pw->qtail] = f;
	pw->qtail = (pw->qtail + 1) % INARA_PW_QUEUE_CAPACITY;
	pw->qcount++;
	pthread_cond_signal(&pw->qcond);
}

static enum inara_pw_format map_spa_format(enum spa_video_format f)
{
	switch (f) {
	case SPA_VIDEO_FORMAT_BGRx: return INARA_PW_FORMAT_BGRX;
	case SPA_VIDEO_FORMAT_BGRA: return INARA_PW_FORMAT_BGRA;
	case SPA_VIDEO_FORMAT_RGBx: return INARA_PW_FORMAT_RGBX;
	case SPA_VIDEO_FORMAT_RGBA: return INARA_PW_FORMAT_RGBA;
	case SPA_VIDEO_FORMAT_RGB: return INARA_PW_FORMAT_RGB;
	case SPA_VIDEO_FORMAT_BGR: return INARA_PW_FORMAT_BGR;
	default: return INARA_PW_FORMAT_UNKNOWN;
	}
}

static int format_bytes_per_pixel(enum inara_pw_format f)
{
	return (f == INARA_PW_FORMAT_RGB || f == INARA_PW_FORMAT_BGR) ? 3 : 4;
}

static int input_pool_linesize(uint32_t width, int bpp, int min_stride)
{
	const int align = 32;
	if (width == 0 || bpp <= 0 || width > (uint32_t)(INT_MAX - (align - 1)) / (uint32_t)bpp)
		return 0;
	int linesize = ((int)width * bpp + align - 1) & ~(align - 1);
	if (min_stride > linesize)
		linesize = min_stride;
	return linesize;
}

// ensure_input_pool grows/replaces the pool when frame geometry or the
// producer's stride requires it. av_buffer_pool_uninit is safe with entries
// still held by queued frames or the filter graph.
static int ensure_input_pool(inara_pw *pw, uint32_t width, uint32_t height,
			     int bpp, int min_stride)
{
	const int linesize = input_pool_linesize(width, bpp, min_stride);
	if (linesize <= 0 || height == 0 || (size_t)height > SIZE_MAX / (size_t)linesize)
		return -1;
	if (pw->pool != NULL && pw->pool_width == width &&
	    pw->pool_height == height && pw->pool_bpp == bpp &&
	    pw->pool_linesize >= min_stride)
		return 0;

	if (pw->pool != NULL)
		av_buffer_pool_uninit(&pw->pool);
	pw->pool = av_buffer_pool_init((size_t)linesize * (size_t)height, NULL);
	if (pw->pool == NULL)
		return -1;
	pw->pool_width = width;
	pw->pool_height = height;
	pw->pool_bpp = bpp;
	pw->pool_linesize = linesize;
	return 0;
}

int inara_pw_frame_layout(uint32_t width, uint32_t height,
			  uint32_t maxsize, uint32_t chunk_offset,
			  uint32_t chunk_size, int32_t chunk_stride,
			  int32_t chunk_flags, int bytes_per_pixel,
			  size_t *offset)
{
	if (offset == NULL || width == 0 || height == 0 || maxsize == 0 ||
	    bytes_per_pixel <= 0 || chunk_stride <= 0 ||
	    (chunk_flags & (SPA_CHUNK_FLAG_CORRUPTED | SPA_CHUNK_FLAG_EMPTY)) != 0)
		return -1;

	// A chunk can contain padding after each row, including the last. The
	// copy reads width*bpp bytes from every row, so only that many bytes of
	// the final stride are required. Compute that exact final-byte extent
	// with overflow checks instead of assuming stride*height is sufficient.
	if ((size_t)width > SIZE_MAX / (size_t)bytes_per_pixel)
		return -1;
	const size_t row = (size_t)width * (size_t)bytes_per_pixel;
	if ((size_t)chunk_stride < row)
		return -1;
	if ((size_t)(height - 1) > (SIZE_MAX - row) / (size_t)chunk_stride)
		return -1;
	const size_t needed = (size_t)(height - 1) * (size_t)chunk_stride + row;

	// SPA defines offset modulo maxsize and clamps size to maxsize. A video
	// frame whose rows wrap around the mapping is not contiguous and is
	// dropped; accepting it here would make the row-wise memcpy read outside
	// the allocation. chunk_size is producer-provided valid-data length and
	// can be smaller than a full frame, particularly during renegotiation.
	const size_t start = (size_t)chunk_offset % (size_t)maxsize;
	const size_t valid = chunk_size < maxsize ? chunk_size : maxsize;
	if (needed > valid || needed > (size_t)maxsize - start)
		return -1;

	*offset = start;
	return 0;
}

static void on_param_changed(void *userdata, uint32_t id,
			     const struct spa_pod *param)
{
	inara_pw *pw = userdata;
	if (id != SPA_PARAM_Format || param == NULL)
		return;

	struct spa_video_info_raw info;
	if (spa_format_video_raw_parse(param, &info) < 0)
		return;

	if (getenv("INARA_PW_DEBUG") != NULL)
		fprintf(stderr, "pipewire: negotiated %ux%u format=%d fps=%u/%u\n",
			info.size.width, info.size.height, info.format,
			info.framerate.num, info.framerate.denom);

	pthread_mutex_lock(&pw->qmutex);
	pw->info = info;
	pw->fmt = map_spa_format(info.format);
	pw->have_format = true;
	pthread_mutex_unlock(&pw->qmutex);
	// Wake waiters in inara_pw_open (stream events run with the loop lock
	// held, which is what pw_thread_loop_signal requires).
	pw_thread_loop_signal(pw->loop, false);
}

static void on_state_changed(void *userdata, enum pw_stream_state old,
			     enum pw_stream_state state, const char *error)
{
	inara_pw *pw = userdata;
	(void)old;
	// Verbose negotiation diagnostics, off unless debugging capture issues.
	if (getenv("INARA_PW_DEBUG") != NULL)
		fprintf(stderr, "pipewire: state %s -> %s (error=%s)\n",
			pw_stream_state_as_string(old),
			pw_stream_state_as_string(state),
			error ? error : "(null)");
	if (state == PW_STREAM_STATE_ERROR) {
		pthread_mutex_lock(&pw->qmutex);
		if (pw->error == NULL)
			pw->error = strdup(error != NULL ? error : "unknown pipewire stream error");
		pthread_cond_broadcast(&pw->qcond);
		pthread_mutex_unlock(&pw->qmutex);
	}
	pw_thread_loop_signal(pw->loop, false);
}

static void on_process(void *userdata)
{
	inara_pw *pw = userdata;
	struct pw_buffer *b = pw_stream_dequeue_buffer(pw->stream);
	if (b == NULL)
		return;

	pthread_mutex_lock(&pw->qmutex);
	if (pw->stopping || !pw->have_format ||
	    pw->fmt == INARA_PW_FORMAT_UNKNOWN) {
		pthread_mutex_unlock(&pw->qmutex);
		pw_stream_queue_buffer(pw->stream, b);
		return;
	}
	const uint32_t width = pw->info.size.width;
	const uint32_t height = pw->info.size.height;
	const enum inara_pw_format fmt = pw->fmt;
	pthread_mutex_unlock(&pw->qmutex);

	struct spa_buffer *buf = b->buffer;
	if (buf->n_datas < 1 || buf->datas[0].data == NULL) {
		pw_stream_queue_buffer(pw->stream, b);
		return;
	}
	struct spa_data *d0 = &buf->datas[0];
	struct spa_chunk *chunk = d0->chunk;
	if (chunk == NULL) {
		pw_stream_queue_buffer(pw->stream, b);
		return;
	}

	// Never trust the negotiated dimensions alone to size the copy: a
	// producer can supply corrupt, empty or short chunks while a virtual
	// display is being created or the format is renegotiated. Negative
	// strides (vertically flipped images) are also rejected rather than
	// flipping them.
	size_t offset;
	if (inara_pw_frame_layout(width, height, d0->maxsize, chunk->offset,
				  chunk->size, chunk->stride, chunk->flags,
				  format_bytes_per_pixel(fmt), &offset) < 0) {
		if (getenv("INARA_PW_DEBUG") != NULL)
			fprintf(stderr,
				"pipewire: dropping invalid chunk: %ux%u bpp=%d flags=%#x offset=%u size=%u maxsize=%u stride=%d\n",
				width, height, format_bytes_per_pixel(fmt), chunk->flags,
				chunk->offset, chunk->size, d0->maxsize, chunk->stride);
		pw_stream_queue_buffer(pw->stream, b);
		return;
	}

	const int bpp = format_bytes_per_pixel(fmt);
	if (ensure_input_pool(pw, width, height, bpp, chunk->stride) < 0) {
		pw_stream_queue_buffer(pw->stream, b);
		return;
	}

	inara_pw_raw_frame *f = calloc(1, sizeof(*f));
	if (f == NULL) {
		pw_stream_queue_buffer(pw->stream, b);
		return;
	}
	f->pixels = av_buffer_pool_get(pw->pool);
	if (f->pixels == NULL) {
		free(f);
		pw_stream_queue_buffer(pw->stream, b);
		return;
	}
	f->stride = pw->pool_linesize;
	f->width = width;
	f->height = height;
	f->format = fmt;

	// The only pixel copy happens while this dequeued buffer is guaranteed
	// alive. Return it before publishing the owned frame so remove_buffer or
	// renegotiation can never leave a delayed consumer reading an old mapping.
	const uint8_t *src = (const uint8_t *)d0->data + offset;
	const size_t row = (size_t)width * (size_t)bpp;
	for (uint32_t y = 0; y < height; y++)
		memcpy(f->pixels->data + (size_t)y * (size_t)f->stride,
		       src + (size_t)y * (size_t)chunk->stride, row);
	pw_stream_queue_buffer(pw->stream, b);

	pthread_mutex_lock(&pw->qmutex);
	queue_push_locked(pw, f);
	pthread_mutex_unlock(&pw->qmutex);
}

static const struct pw_stream_events stream_events = {
	PW_VERSION_STREAM_EVENTS,
	.state_changed = on_state_changed,
	.param_changed = on_param_changed,
	.process = on_process,
};

// build_params builds the stream connection parameter: one Enumerated-format
// parameter constraining negotiation to raw video in one of our RGB formats
// (32-bit with padding/alpha, or 24-bit). Buffer data types are deliberately
// NOT restricted with a second ParamBuffers pod: with the data type
// unrestricted the compositor picks a memory type libpipewire presents
// mapped for readable memory thanks to PW_STREAM_FLAG_MAP_BUFFERS, while
// offering any restriction makes GNOME/Mutter fail negotiation with "no
// more input formats".
static void build_params(uint8_t *podbuf, size_t podbuf_size, uint32_t width,
			 uint32_t height, uint32_t framerate,
			 const struct spa_pod **params, int *n_params)
{
	struct spa_pod_builder b = SPA_POD_BUILDER_INIT(podbuf, podbuf_size);
	const struct spa_rectangle def_size = SPA_RECTANGLE(
		width != 0 ? width : 1920, height != 0 ? height : 1080);
	const struct spa_rectangle min_size = SPA_RECTANGLE(1, 1);
	const struct spa_rectangle max_size = SPA_RECTANGLE(8192, 8192);
	const struct spa_fraction def_fps =
		SPA_FRACTION(framerate != 0 ? framerate : 30, 1);
	// The ranges are deliberately permissive (down to 0/1 fps): GNOME/Mutter
	// picks from the intersection with its own offer, and a too-strict range
	// makes the node fail negotiation with "no more input formats".
	const struct spa_fraction min_fps = SPA_FRACTION(0, 1);
	const struct spa_fraction max_fps = SPA_FRACTION(1000, 1);

	params[0] = spa_pod_builder_add_object(
		&b, SPA_TYPE_OBJECT_Format, SPA_PARAM_EnumFormat,
		SPA_FORMAT_mediaType, SPA_POD_Id(SPA_MEDIA_TYPE_video),
		SPA_FORMAT_mediaSubtype, SPA_POD_Id(SPA_MEDIA_SUBTYPE_raw),
		SPA_FORMAT_VIDEO_format,
		SPA_POD_CHOICE_ENUM_Id(7, SPA_VIDEO_FORMAT_BGRx,
				       SPA_VIDEO_FORMAT_BGRx,
				       SPA_VIDEO_FORMAT_RGBx,
				       SPA_VIDEO_FORMAT_RGBA,
				       SPA_VIDEO_FORMAT_BGRA,
				       SPA_VIDEO_FORMAT_RGB,
				       SPA_VIDEO_FORMAT_BGR),
		SPA_FORMAT_VIDEO_size,
		SPA_POD_CHOICE_RANGE_Rectangle(&def_size, &min_size, &max_size),
		SPA_FORMAT_VIDEO_framerate,
		SPA_POD_CHOICE_RANGE_Fraction(&def_fps, &min_fps, &max_fps));

	*n_params = 1;
}

static char *dup_printf(const char *prefix, const char *detail)
{
	char *m = malloc(strlen(prefix) + strlen(detail) + 1);
	if (m != NULL)
		(void)strcat(strcpy(m, prefix), detail);
	return m;
}

int inara_pw_open(int remote_fd, uint32_t node_id, uint32_t width,
		  uint32_t height, uint32_t framerate, int timeout_seconds,
		  inara_pw **out, char **errmsg)
{
	static pthread_mutex_t init_once_mutex = PTHREAD_MUTEX_INITIALIZER;
	static bool pw_initialized;

	*errmsg = NULL;
	*out = NULL;

	// pw_init is documented as idempotent; guard it anyway so concurrent
	// opens never double-initialize (in practice there is one streamer).
	pthread_mutex_lock(&init_once_mutex);
	if (!pw_initialized) {
		pw_init(NULL, NULL);
		pw_initialized = true;
	}
	pthread_mutex_unlock(&init_once_mutex);

	inara_pw *pw = calloc(1, sizeof(*pw));
	if (pw == NULL) {
		*errmsg = strdup("out of memory");
		return 1;
	}
	pthread_mutex_init(&pw->qmutex, NULL);
	pthread_cond_init(&pw->qcond, NULL);

	pw->loop = pw_thread_loop_new("inara-capture", NULL);
	if (pw->loop == NULL) {
		*errmsg = strdup("pw_thread_loop_new failed (is PipeWire installed?)");
		goto fail;
	}
	pw->context = pw_context_new(pw_thread_loop_get_loop(pw->loop), NULL, 0);
	if (pw->context == NULL) {
		*errmsg = strdup("pw_context_new failed");
		goto fail;
	}

	pw_thread_loop_lock(pw->loop);
	if (pw_thread_loop_start(pw->loop) < 0) {
		pw_thread_loop_unlock(pw->loop);
		*errmsg = strdup("pw_thread_loop_start failed");
		goto fail;
	}

	// The remote fd comes from the portal's OpenPipeWireRemote; duplicate
	// it because pw_context_connect_fd takes ownership.
	pw->core = pw_context_connect_fd(pw->context, dup(remote_fd), NULL, 0);
	if (pw->core == NULL) {
		pw_thread_loop_unlock(pw->loop);
		*errmsg = dup_printf("could not connect to the PipeWire remote: ",
				     strerror(errno));
		goto fail;
	}

	pw->stream = pw_stream_new(pw->core, "inara desktop capture",
				   pw_properties_new(PW_KEY_MEDIA_TYPE, "Video",
						     PW_KEY_MEDIA_CATEGORY, "Capture",
						     PW_KEY_MEDIA_ROLE, "Screen",
						     NULL));
	if (pw->stream == NULL) {
		pw_thread_loop_unlock(pw->loop);
		*errmsg = strdup("pw_stream_new failed");
		goto fail;
	}
	pw_stream_add_listener(pw->stream, &pw->stream_listener,
			       &stream_events, pw);

	uint8_t podbuf[1024];
	const struct spa_pod *params[1];
	int n_params = 0;
	build_params(podbuf, sizeof(podbuf), width, height, framerate, params,
		     &n_params);

	if (pw_stream_connect(pw->stream, PW_DIRECTION_INPUT, node_id,
			      PW_STREAM_FLAG_AUTOCONNECT |
			      PW_STREAM_FLAG_MAP_BUFFERS,
			      params, n_params) < 0) {
		pw_thread_loop_unlock(pw->loop);
		*errmsg = dup_printf("pw_stream_connect failed: ", strerror(errno));
		goto fail;
	}

	// Wait until the stream is STREAMING (format negotiated and buffers
	// flowing) or reaches an error state, with a bounded timeout. The event
	// handlers wake this loop with pw_thread_loop_signal; the deadline uses
	// the loop's own clock (which need not be CLOCK_REALTIME).
	struct timespec deadline;
	pw_thread_loop_get_time(pw->loop, &deadline,
				(timeout_seconds > 0 ? (int64_t)timeout_seconds : 15) *
				SPA_NSEC_PER_SEC);
	for (;;) {
		const char *serror = NULL;
		enum pw_stream_state state =
			pw_stream_get_state(pw->stream, &serror);
		if (state == PW_STREAM_STATE_STREAMING)
			break;
		if (state == PW_STREAM_STATE_ERROR) {
			pw_thread_loop_unlock(pw->loop);
			*errmsg = dup_printf("pipewire stream error: ",
					     serror != NULL ? serror : "unknown error");
			goto fail;
		}
		if (pw_thread_loop_timed_wait_full(pw->loop, &deadline) < 0) {
			pw_thread_loop_unlock(pw->loop);
			*errmsg = strdup("timed out waiting for the pipewire stream to start");
			goto fail;
		}
	}
	pw_thread_loop_unlock(pw->loop);

	*out = pw;
	return 0;

fail:;
	char *m = *errmsg;
	inara_pw_destroy(pw);
	*errmsg = m; // inara_pw_destroy must not clobber the message
	return 1;
}

void inara_pw_negotiated_format(const inara_pw *pw, uint32_t *width,
				uint32_t *height, enum inara_pw_format *format)
{
	inara_pw *m = (inara_pw *)pw;
	pthread_mutex_lock(&m->qmutex);
	*width = m->have_format ? m->info.size.width : 0;
	*height = m->have_format ? m->info.size.height : 0;
	*format = m->have_format ? m->fmt : INARA_PW_FORMAT_UNKNOWN;
	pthread_mutex_unlock(&m->qmutex);
}

void inara_pw_negotiated_framerate(const inara_pw *pw, uint32_t *num,
				   uint32_t *denom)
{
	inara_pw *m = (inara_pw *)pw;
	pthread_mutex_lock(&m->qmutex);
	uint32_t n = 0, d = 0;
	if (m->have_format && m->info.framerate.denom != 0 &&
	    m->info.framerate.num != 0) {
		n = m->info.framerate.num;
		d = m->info.framerate.denom;
	}
	pthread_mutex_unlock(&m->qmutex);
	*num = n;
	*denom = d;
}

void inara_pw_raw_frame_info(const inara_pw_raw_frame *f, uint32_t *width,
			     uint32_t *height, enum inara_pw_format *format,
			     int32_t *stride)
{
	*width = f->width;
	*height = f->height;
	*format = f->format;
	*stride = f->stride;
}

int inara_pw_read_raw(inara_pw *pw, inara_pw_raw_frame **out, char **errmsg)
{
	*out = NULL;
	*errmsg = NULL;

	pthread_mutex_lock(&pw->qmutex);
	for (;;) {
		if (pw->qcount > 0) {
			inara_pw_raw_frame *f = pw->queue[pw->qhead];
			pw->qhead = (pw->qhead + 1) % INARA_PW_QUEUE_CAPACITY;
			pw->qcount--;
			pthread_mutex_unlock(&pw->qmutex);
			*out = f;
			return 0;
		}
		if (pw->error != NULL) {
			*errmsg = strdup(pw->error);
			pthread_mutex_unlock(&pw->qmutex);
			return 2;
		}
		if (pw->stopping) {
			pthread_mutex_unlock(&pw->qmutex);
			return 1;
		}
		pthread_cond_wait(&pw->qcond, &pw->qmutex);
	}
}

void *inara_pw_raw_frame_buffer_ref(const inara_pw_raw_frame *f)
{
	if (f == NULL || f->pixels == NULL)
		return NULL;
	return av_buffer_ref(f->pixels);
}

void inara_pw_raw_frame_release(inara_pw *pw, inara_pw_raw_frame *f)
{
	(void)pw;
	if (f == NULL)
		return;
	// The producer buffer was returned in on_process. Only our owned pool
	// reference remains; AVFrame/filter references are independent.
	av_buffer_unref(&f->pixels);
	free(f);
}

void inara_pw_request_stop(inara_pw *pw)
{
	if (pw == NULL)
		return;
	pthread_mutex_lock(&pw->qmutex);
	pw->stopping = true;
	pthread_cond_broadcast(&pw->qcond);
	pthread_mutex_unlock(&pw->qmutex);
}

void inara_pw_destroy(inara_pw *pw)
{
	if (pw == NULL)
		return;

	inara_pw_request_stop(pw);

	if (pw->loop != NULL)
		pw_thread_loop_lock(pw->loop);
	if (pw->stream != NULL)
		pw_stream_disconnect(pw->stream);
	if (pw->loop != NULL) {
		pw_thread_loop_unlock(pw->loop);
		pw_thread_loop_stop(pw->loop);
	}
	if (pw->stream != NULL)
		pw_stream_destroy(pw->stream);
	pw->stream = NULL;
	if (pw->core != NULL)
		pw_core_disconnect(pw->core);
	if (pw->context != NULL)
		pw_context_destroy(pw->context);
	if (pw->loop != NULL)
		pw_thread_loop_destroy(pw->loop);

	// Drain owned queued pixel references.
	pthread_mutex_lock(&pw->qmutex);
	while (pw->qcount > 0) {
		inara_pw_raw_frame_release(pw, pw->queue[pw->qhead]);
		pw->qhead = (pw->qhead + 1) % INARA_PW_QUEUE_CAPACITY;
		pw->qcount--;
	}
	pthread_mutex_unlock(&pw->qmutex);
	if (pw->pool != NULL)
		av_buffer_pool_uninit(&pw->pool);

	free(pw->error);
	pthread_cond_destroy(&pw->qcond);
	pthread_mutex_destroy(&pw->qmutex);
	free(pw);
}
