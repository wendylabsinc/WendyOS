#include <jni.h>
#include <stdlib.h>
#include <string.h>
#include "WendyNative.h"

static char *copy_request(JNIEnv *env, jbyteArray request) {
    jsize len = (*env)->GetArrayLength(env, request);
    char *buf = calloc((size_t)len + 1, 1);
    if (buf) (*env)->GetByteArrayRegion(env, request, 0, len, (jbyte *)buf);
    return buf;
}

static jbyteArray response_bytes(JNIEnv *env, char *reply) {
    if (!reply) return NULL;
    size_t length = strlen(reply);
    jbyteArray out = length <= INT32_MAX ? (*env)->NewByteArray(env, (jsize)length) : NULL;
    if (out) (*env)->SetByteArrayRegion(env, out, 0, (jsize)length, (jbyte *)reply);
    free(reply);
    return out;
}

JNIEXPORT jlong JNICALL Java_dev_wendy_camera_Bridge_start(JNIEnv *env, jobject self) {
    return WendyCameraStart();
}

JNIEXPORT void JNICALL Java_dev_wendy_camera_Bridge_cancel(JNIEnv *env, jobject self, jlong id) {
    WendyCameraCancel(id);
}

JNIEXPORT jbyteArray JNICALL Java_dev_wendy_camera_Bridge_call(JNIEnv *env, jobject self, jlong id, jbyteArray request) {
    char *buf = copy_request(env, request);
    if (!buf) {
        if (id) WendyCameraCancel(id);
        return NULL;
    }
    char *reply = id ? WendyCameraRun(id, buf) : WendyCameraCall(buf);
    free(buf);
    return response_bytes(env, reply);
}

// A global reference keeps the store alive through the final in-flight operation.
// Go may invoke it on threads unrelated to the original JNI call.
typedef struct {
    JavaVM *vm;
    jobject store;
    jmethodID load, save, clear;
} Store;

static JNIEnv *enter(Store *s, int *attached) {
    JNIEnv *env = NULL;
    jint status = (*s->vm)->GetEnv(s->vm, (void **)&env, JNI_VERSION_1_6);
    *attached = status == JNI_EDETACHED;
    if (*attached) status = (*s->vm)->AttachCurrentThread(s->vm, &env, NULL);
    return status == JNI_OK ? env : NULL;
}

static int finish(Store *s, JNIEnv *env, int attached, int failed) {
    // Storage exceptions become the bridge's typed storage failure.
    if ((*env)->ExceptionCheck(env)) {
        (*env)->ExceptionClear(env);
        failed = 1;
    }
    if (attached) (*s->vm)->DetachCurrentThread(s->vm);
    return failed;
}

static int load_store(void *context, void **data, size_t *length) {
    Store *s = context;
    int attached;
    JNIEnv *env = enter(s, &attached);
    if (!env) return 1;
    *data = NULL;
    *length = 0;
    jbyteArray record = (*env)->CallObjectMethod(env, s->store, s->load);
    if ((*env)->ExceptionCheck(env) || !record) return finish(s, env, attached, 0);
    jsize len = (*env)->GetArrayLength(env, record);
    void *buffer = len ? malloc((size_t)len) : NULL;
    if (buffer) (*env)->GetByteArrayRegion(env, record, 0, len, buffer);
    (*env)->DeleteLocalRef(env, record);
    if (finish(s, env, attached, !buffer)) {
        free(buffer);
        return 1;
    }
    *data = buffer;
    *length = (size_t)len;
    return 0;
}

static int save_store(void *context, const void *data, size_t length) {
    Store *s = context;
    if (!length || length > INT32_MAX) return 1;
    int attached;
    JNIEnv *env = enter(s, &attached);
    if (!env) return 1;
    jbyteArray record = (*env)->NewByteArray(env, (jsize)length);
    if (record) {
        (*env)->SetByteArrayRegion(env, record, 0, (jsize)length, data);
        if (!(*env)->ExceptionCheck(env)) (*env)->CallVoidMethod(env, s->store, s->save, record);
        (*env)->DeleteLocalRef(env, record);
    }
    return finish(s, env, attached, !record);
}

static int clear_store(void *context) {
    Store *s = context;
    int attached;
    JNIEnv *env = enter(s, &attached);
    if (!env) return 1;
    (*env)->CallVoidMethod(env, s->store, s->clear);
    return finish(s, env, attached, 0);
}

static void release_store(void *context) {
    Store *s = context;
    int attached;
    JNIEnv *env = enter(s, &attached);
    if (env) {
        (*env)->DeleteGlobalRef(env, s->store);
        if (attached) (*s->vm)->DetachCurrentThread(s->vm);
    }
    free(s);
}

JNIEXPORT jbyteArray JNICALL Java_dev_wendy_camera_Bridge_account(JNIEnv *env, jobject self, jbyteArray request, jobject store) {
    char *buf = copy_request(env, request);
    if (!buf) return NULL;
    Store *s = calloc(1, sizeof(*s));
    if (!s || (*env)->GetJavaVM(env, &s->vm) != JNI_OK) goto fail;
    jclass cls = (*env)->GetObjectClass(env, store);
    if (!cls) goto fail;
    s->load = (*env)->GetMethodID(env, cls, "load", "()[B");
    if (!s->load) goto fail;
    s->save = (*env)->GetMethodID(env, cls, "save", "([B)V");
    if (!s->save) goto fail;
    s->clear = (*env)->GetMethodID(env, cls, "clear", "()V");
    if (!s->clear) goto fail;
    s->store = (*env)->NewGlobalRef(env, store);
    if (!s->store) goto fail;
    WendyCredentialStore callbacks = {s, load_store, save_store, clear_store, release_store};
    char *reply = WendyCameraAccount(buf, callbacks);
    free(buf);
    return response_bytes(env, reply);
fail:
    free(s);
    free(buf);
    return NULL;
}

// Return an owned Java byte[] on success or an ASCII error code on failure.
// No JNI array is pinned while the native stream may block.
JNIEXPORT jobject JNICALL Java_dev_wendy_camera_Bridge_next(JNIEnv *env, jobject self, jlong handle) {
    WendyCameraChunk chunk = WendyCameraNext(handle);
    if (chunk.failure) {
        jstring code = (*env)->NewStringUTF(env, chunk.failure);
        free(chunk.failure);
        return code;
    }
    jbyteArray out = NULL;
    if (chunk.length <= INT32_MAX) {
        jsize size = (jsize)chunk.length;
        out = (*env)->NewByteArray(env, size);
        if (out && size) {
            (*env)->SetByteArrayRegion(env, out, 0, size, (const jbyte *)chunk.data);
        }
    }
    free(chunk.data);
    return out;
}
