/* Linked into the pinned nvmf_tgt. Never export or map a device to clear it.
 * Only one I/O is outstanding. The descriptor pins the bdev across both
 * passes, and its exclusive writer claim prevents target attachment.
 */
#include "spdk/stdinc.h"
#include "spdk/bdev_module.h"
#include "spdk/env.h"
#include "spdk/rpc.h"
#include "spdk/thread.h"

#define CHUNK (1024U * 1024U)

struct init_lvol {
	struct spdk_jsonrpc_request *request;
	struct spdk_bdev_desc *desc;
	struct spdk_io_channel *ch;
	struct spdk_uuid uuid;
	char *alias;
	void *buf;
	uint64_t bytes;
	uint64_t offset;
	uint64_t length;
	bool verify_only;
	bool reading;
	bool cancelled;
	bool watching;
};

static const struct spdk_json_object_decoder fields[] = {
	{"alias", offsetof(struct init_lvol, alias), spdk_json_decode_string, false},
	{"uuid", offsetof(struct init_lvol, uuid), spdk_json_decode_uuid, false},
	{"bytes", offsetof(struct init_lvol, bytes), spdk_json_decode_uint64, false},
	{"verify_only", offsetof(struct init_lvol, verify_only), spdk_json_decode_bool, false},
};

static struct spdk_bdev_module owner = {.name = "distort_initializer"};
static const unsigned char zeros[CHUNK];

static void
disconnected(struct spdk_jsonrpc_server_conn *conn, void *arg)
{
	struct init_lvol *job = arg;

	job->watching = false;
	job->cancelled = true;
}

static void
device_event(enum spdk_bdev_event_type type, struct spdk_bdev *bdev, void *arg)
{
	struct init_lvol *job = arg;

	job->cancelled = true;
}

static void
finish(struct init_lvol *job, const char *error)
{
	struct spdk_json_write_ctx *w;

	if (job->watching) {
		spdk_jsonrpc_conn_del_close_cb(spdk_jsonrpc_get_conn(job->request), disconnected, job);
	}
	if (job->ch) {
		spdk_put_io_channel(job->ch);
	}
	if (job->desc) {
		spdk_bdev_close(job->desc);
	}
	if (job->buf) {
		spdk_dma_free(job->buf);
	}
	if (error) {
		spdk_jsonrpc_send_error_response_fmt(job->request, SPDK_JSONRPC_ERROR_INTERNAL_ERROR,
				"%s at offset %" PRIu64, error, job->offset);
	} else {
		w = spdk_jsonrpc_begin_result(job->request);
		if (w) {
			spdk_json_write_uint64(w, job->bytes);
			spdk_jsonrpc_end_result(job->request, w);
		}
	}
	free(job->alias);
	free(job);
}

static void submit(struct init_lvol *job);

static void
completed(struct spdk_bdev_io *io, bool success, void *arg)
{
	struct init_lvol *job = arg;

	spdk_bdev_free_io(io);
	if (!success || job->cancelled) {
		finish(job, "lvol initialization interrupted");
		return;
	}
	if (job->reading && memcmp(job->buf, zeros, job->length) != 0) {
		finish(job, "nonzero lvol read-back");
		return;
	}
	job->offset += job->length;
	if (job->offset == job->bytes) {
		if (job->reading) {
			finish(job, NULL);
			return;
		}
		job->reading = true;
		job->offset = 0;
		if (spdk_bdev_has_write_cache(spdk_bdev_desc_get_bdev(job->desc))) {
			job->length = 0;
			if (spdk_bdev_flush(job->desc, job->ch, 0, job->bytes, completed, job) != 0) {
				finish(job, "lvol flush failed");
			}
			return;
		}
	}
	submit(job);
}

static void
submit(struct init_lvol *job)
{
	int rc;

	job->length = spdk_min(job->bytes - job->offset, CHUNK);
	if (job->reading) {
		memset(job->buf, 0xa5, job->length);
		rc = spdk_bdev_read(job->desc, job->ch, job->buf, job->offset, job->length, completed, job);
	} else {
		rc = spdk_bdev_write(job->desc, job->ch, job->buf, job->offset, job->length, completed, job);
	}
	if (rc != 0) {
		finish(job, "lvol I/O submission failed");
	}
}

static void
initialize_lvol(struct spdk_jsonrpc_request *request, const struct spdk_json_val *params)
{
	struct init_lvol *job = calloc(1, sizeof(*job));
	struct spdk_bdev *bdev;
	uint32_t block;

	if (!job) {
		spdk_jsonrpc_send_error_response(request, SPDK_JSONRPC_ERROR_INTERNAL_ERROR, "out of memory");
		return;
	}
	job->request = request;
	if (!params || spdk_json_decode_object(params, fields, SPDK_COUNTOF(fields), job) != 0 ||
	    !job->bytes || strncmp(job->alias, "lvs_", 4) != 0 || !strstr(job->alias, "/vol-")) {
		finish(job, "invalid initialization request");
		return;
	}
	if (spdk_bdev_open_ext(job->alias, false, device_event, job, &job->desc) != 0) {
		finish(job, "cannot open lvol");
		return;
	}
	bdev = spdk_bdev_desc_get_bdev(job->desc);
	block = spdk_bdev_get_block_size(bdev);
	if (strcmp(spdk_bdev_get_module_name(bdev), "lvol") != 0 ||
	    spdk_uuid_compare(spdk_bdev_get_uuid(bdev), &job->uuid) != 0 ||
	    !block || CHUNK % block || job->bytes % block || spdk_bdev_get_md_size(bdev) ||
	    spdk_bdev_get_num_blocks(bdev) != job->bytes / block) {
		finish(job, "wrong lvol identity or geometry");
		return;
	}
	/* The lab can independently check the full range before CSI staging.
	 * A read-only descriptor in that mode can never submit writes. */
	job->reading = job->verify_only;
	if (!job->verify_only && spdk_bdev_module_claim_bdev_desc(job->desc,
			SPDK_BDEV_CLAIM_READ_MANY_WRITE_ONE, NULL, &owner) != 0) {
		finish(job, "lvol already in use");
		return;
	}
	job->ch = spdk_bdev_get_io_channel(job->desc);
	job->buf = spdk_dma_zmalloc(CHUNK, spdk_max(spdk_bdev_get_buf_align(bdev), 4096), NULL);
	if (!job->ch || !job->buf ||
	    spdk_jsonrpc_conn_add_close_cb(spdk_jsonrpc_get_conn(request), disconnected, job) != 0) {
		finish(job, "cannot prepare lvol I/O");
		return;
	}
	job->watching = true;
	submit(job);
}

SPDK_RPC_REGISTER("distort_lvol_initialize", initialize_lvol, SPDK_RPC_RUNTIME)
