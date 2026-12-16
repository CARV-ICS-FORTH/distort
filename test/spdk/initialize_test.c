/* Standalone in-memory test of the actual nvmf_tgt RPC callbacks.
 * Include the pinned headers for API type checking. No SPDK process,
 * libraries, hugepages, devices or privileges are needed. */
#include "spdk/stdinc.h"
#include "spdk/bdev_module.h"
#include "spdk/env.h"
#include "spdk/rpc.h"
#include "spdk/thread.h"

#undef SPDK_RPC_REGISTER
#define SPDK_RPC_REGISTER(name, fn, mask)
#include "../../internal/agent/plugins/spdk/initialize.c"

enum fault {
	OK, CACHE, VERIFY_ONLY, BUSY, OTHER_MODULE, WRONG_UUID, WRONG_SIZE,
	IO_ERROR, SUBMIT_ERROR, FLUSH_ERROR, STALE_TAIL, DISCONNECT, REMOVE
};
static enum fault fault;
static unsigned char media[2 * CHUNK + 4096 + 2];
#define SIZE (sizeof(media) - 2)
static uint64_t written, checked, result;
static unsigned int errors, closed, flushes;
static bool claimed;
static struct spdk_bdev disk;

/* Stand-ins for the request decoder, completion and descriptor management. */
int
spdk_json_decode_object(const struct spdk_json_val *params, const struct spdk_json_object_decoder *d,
			size_t count, void *out)
{
	struct init_lvol *job = out;
	job->alias = strdup("lvs_base/vol-abc");
	job->bytes = SIZE;
	job->verify_only = fault == VERIFY_ONLY;
	return 0;
}
int spdk_json_decode_uuid(const struct spdk_json_val *v, void *o) { abort(); }
int spdk_json_decode_uint64(const struct spdk_json_val *v, void *o) { abort(); }
int spdk_json_decode_string(const struct spdk_json_val *v, void *o) { abort(); }
int spdk_json_decode_bool(const struct spdk_json_val *v, void *o) { abort(); }
void spdk_jsonrpc_send_error_response(struct spdk_jsonrpc_request *r, int code, const char *m) { errors++; }
void spdk_jsonrpc_send_error_response_fmt(struct spdk_jsonrpc_request *r, int code, const char *m, ...) { errors++; }
struct spdk_json_write_ctx *spdk_jsonrpc_begin_result(struct spdk_jsonrpc_request *r) { return (void *)&disk; }
int spdk_json_write_uint64(struct spdk_json_write_ctx *w, uint64_t n) { result = n; return 0; }
void spdk_jsonrpc_end_result(struct spdk_jsonrpc_request *r, struct spdk_json_write_ctx *w) {}
struct spdk_jsonrpc_server_conn *spdk_jsonrpc_get_conn(struct spdk_jsonrpc_request *r) { return NULL; }
int spdk_jsonrpc_conn_add_close_cb(struct spdk_jsonrpc_server_conn *c, spdk_jsonrpc_conn_closed_fn fn, void *a) { return 0; }
int spdk_jsonrpc_conn_del_close_cb(struct spdk_jsonrpc_server_conn *c, spdk_jsonrpc_conn_closed_fn fn, void *a) { return 0; }
void *spdk_dma_zmalloc(size_t size, size_t align, uint64_t *unused) { return calloc(1, size); }
void spdk_dma_free(void *buf) { free(buf); }
int
spdk_bdev_open_ext(const char *name, bool write, spdk_bdev_event_cb_t event_cb,
		   void *arg, struct spdk_bdev_desc **desc)
{
	assert(!write && !strcmp(name, "lvs_base/vol-abc"));
	*desc = (void *)&disk;
	return 0;
}
int
spdk_bdev_module_claim_bdev_desc(struct spdk_bdev_desc *d, enum spdk_bdev_claim_type type,
				 struct spdk_bdev_claim_opts *opts, struct spdk_bdev_module *module)
{
	assert(type == SPDK_BDEV_CLAIM_READ_MANY_WRITE_ONE && fault != VERIFY_ONLY);
	if (fault == BUSY) {
		return -EBUSY;
	}
	claimed = true;
	return 0;
}
void spdk_bdev_close(struct spdk_bdev_desc *d) { closed++; claimed = false; }
struct spdk_bdev *spdk_bdev_desc_get_bdev(struct spdk_bdev_desc *d) { return &disk; }
uint32_t spdk_bdev_get_block_size(const struct spdk_bdev *b) { return 4096; }
uint64_t spdk_bdev_get_num_blocks(const struct spdk_bdev *b) { return SIZE / 4096 + (fault == WRONG_SIZE); }
uint32_t spdk_bdev_get_md_size(const struct spdk_bdev *b) { return 0; }
const char *spdk_bdev_get_module_name(const struct spdk_bdev *b) { return fault == OTHER_MODULE ? "nvme" : "lvol"; }
const struct spdk_uuid *spdk_bdev_get_uuid(const struct spdk_bdev *b) { return &b->uuid; }
int spdk_uuid_compare(const struct spdk_uuid *a, const struct spdk_uuid *b) { return fault == WRONG_UUID; }
size_t spdk_bdev_get_buf_align(const struct spdk_bdev *b) { return 4096; }
struct spdk_io_channel *spdk_bdev_get_io_channel(struct spdk_bdev_desc *d) { return (void *)&disk; }
void spdk_put_io_channel(struct spdk_io_channel *ch) {}
void spdk_bdev_free_io(struct spdk_bdev_io *io) {}
bool spdk_bdev_has_write_cache(const struct spdk_bdev *b) { return fault == CACHE || fault == FLUSH_ERROR; }

int
spdk_bdev_write(struct spdk_bdev_desc *d, struct spdk_io_channel *ch, void *buf,
		uint64_t off, uint64_t len, spdk_bdev_io_completion_cb cb, void *arg)
{
	assert(claimed && off == written && len <= CHUNK && off + len <= SIZE && checked == 0);
	if (fault == SUBMIT_ERROR) {
		return -ENOMEM;
	}
	memcpy(media + 1 + off, buf, len);
	written += len;
	if (fault == DISCONNECT) {
		disconnected(NULL, arg);
	} else if (fault == REMOVE) {
		device_event(SPDK_BDEV_EVENT_REMOVE, &disk, arg);
	}
	cb(NULL, fault != IO_ERROR, arg);
	return 0;
}

int
spdk_bdev_flush(struct spdk_bdev_desc *d, struct spdk_io_channel *ch, uint64_t off,
		uint64_t len, spdk_bdev_io_completion_cb cb, void *arg)
{
	assert(claimed && written == SIZE && off == 0 && len == SIZE && checked == 0);
	flushes++;
	cb(NULL, fault != FLUSH_ERROR, arg);
	return 0;
}

int
spdk_bdev_read(struct spdk_bdev_desc *d, struct spdk_io_channel *ch, void *buf,
	       uint64_t off, uint64_t len, spdk_bdev_io_completion_cb cb, void *arg)
{
	assert((fault == VERIFY_ONLY || (claimed && written == SIZE)) && off == checked && off + len <= SIZE);
	assert(fault != CACHE || flushes == 1);
	memcpy(buf, media + 1 + off, len);
	checked += len;
	if (fault == STALE_TAIL && checked == SIZE) {
		((unsigned char *)buf)[len - 1] = 1;
	}
	cb(NULL, true, arg);
	return 0;
}

int
main(void)
{
	struct spdk_json_val params = {};

	for (fault = OK; fault <= REMOVE; fault++) {
		memset(media, 0x7f, sizeof(media));
		if (fault == VERIFY_ONLY) {
			memset(media + 1, 0, SIZE);
		}
		written = checked = result = errors = closed = flushes = 0;
		initialize_lvol(NULL, &params);
		assert(!claimed && closed == 1 && media[0] == 0x7f && media[SIZE + 1] == 0x7f);
		if (fault <= VERIFY_ONLY) {
			assert(!errors && result == SIZE && checked == SIZE);
			assert(written == (fault == VERIFY_ONLY ? 0 : SIZE));
		} else {
			assert(errors == 1 && result == 0);
			if (fault <= WRONG_SIZE) {
				assert(!written && !checked);
			}
			if (fault == DISCONNECT || fault == REMOVE || fault == IO_ERROR) {
				assert(written == CHUNK && !checked);
			}
		}
	}
	puts("F26 SPDK callback tests passed");
	return 0;
}
