UNAME_S := $(shell uname -s)

ifeq ($(UNAME_S),Darwin)
  SDK_PATH := $(shell xcrun -sdk macosx --show-sdk-path 2>/dev/null)
  ifneq ($(SDK_PATH),)
    CC := xcrun -sdk macosx clang
  endif
endif

CC ?= cc
CFLAGS ?= -O2 -std=c11 -Wall -Wextra -Werror -fno-fast-math -Iinclude
LDFLAGS ?= -lm -lpthread

COMMON_SRCS := \
	common/reader.c \
	common/unicode.c \
	common/extract.c \
	common/crc32.c \
	common/hash_table.c \
	common/reducer.c \
	common/quantize.c

CPU_SRCS := \
	cpu/scheduler.c \
	cpu/worker.c

CORE_OBJS := $(COMMON_SRCS:.c=.o) $(CPU_SRCS:.c=.o)

TARGET := tokendb-lexicon
TARGET_CPU := tokendb-lexicon-cpu
TARGET_EXTRACT := tokendb-extract
TARGET_COMPOUND := tokendb-compound

EXTRACT_SRCS := \
	common/bucket_sort.c \
	cpu/zone_extract.c \
	extract_main.c
EXTRACT_OBJS := $(EXTRACT_SRCS:.c=.o)

COMPOUND_SRCS := \
	common/unicode.c \
	common/viterbi.c \
	common/compound.c \
	compound_main.c
COMPOUND_OBJS := $(COMPOUND_SRCS:.c=.o)

ENABLE_METAL ?= auto
ifeq ($(ENABLE_METAL),auto)
  ifeq ($(UNAME_S),Darwin)
    ENABLE_METAL := 1
  else
    ENABLE_METAL := 0
  endif
endif

ifeq ($(ENABLE_METAL),1)
  OBJCFLAGS := -O2 -std=c11 -Wall -Wextra -Werror -fno-fast-math -fobjc-arc -Iinclude -DTOKENDB_ENABLE_METAL=1
  METAL_SRCS := metal/host.m
  METAL_OBJS := $(METAL_SRCS:.m=.o)
  METAL_LDFLAGS := -framework Foundation -framework Metal
  METAL_CFLAGS := -DTOKENDB_ENABLE_METAL=1
else
  METAL_OBJS :=
  METAL_LDFLAGS :=
  METAL_CFLAGS :=
endif

.PHONY: all cpu extract compound clean

all: $(TARGET) $(TARGET_EXTRACT) $(TARGET_COMPOUND)

cpu: $(TARGET_CPU) $(TARGET_EXTRACT) $(TARGET_COMPOUND)

extract: $(TARGET_EXTRACT)

compound: $(TARGET_COMPOUND)

$(TARGET_COMPOUND): $(COMPOUND_OBJS)
	$(CC) $(CFLAGS) -o $@ $^ -lm

$(TARGET_EXTRACT): $(EXTRACT_OBJS)
	$(CC) $(CFLAGS) -o $@ $^ -lz -lpthread

main_cpu.o: main.c include/lexicon.h
	$(CC) $(CFLAGS) -c -o $@ $<

$(TARGET_CPU): $(CORE_OBJS) main_cpu.o
	$(CC) $(CFLAGS) -o $@ $^ $(LDFLAGS)

ifeq ($(ENABLE_METAL),1)
main_metal.o: main.c include/lexicon.h
	$(CC) $(CFLAGS) $(METAL_CFLAGS) -c -o $@ $<

metal/host.o: metal/host.m include/lexicon.h include/metal_types.h
	$(CC) $(OBJCFLAGS) -c -o $@ $<

$(TARGET): $(CORE_OBJS) main_metal.o $(METAL_OBJS)
	$(CC) -o $@ $^ $(LDFLAGS) $(METAL_LDFLAGS)
else
$(TARGET): $(CORE_OBJS) main_cpu.o
	$(CC) $(CFLAGS) -o $@ $^ $(LDFLAGS)
endif

%.o: %.c include/lexicon.h include/zone_extract.h include/viterbi.h include/compound.h
	$(CC) $(CFLAGS) -c -o $@ $<

clean:
	rm -f $(COMMON_SRCS:.c=.o) $(CPU_SRCS:.c=.o) $(EXTRACT_OBJS) $(COMPOUND_OBJS) main_cpu.o main_metal.o metal/host.o $(TARGET) $(TARGET_CPU) $(TARGET_EXTRACT) $(TARGET_COMPOUND)
