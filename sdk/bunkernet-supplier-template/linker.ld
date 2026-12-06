ENTRY(_start)

SECTIONS {
    . = 0x1000;
    .text : {
        KEEP(*(.text.entry))
        *(.text .text.*)
    }
    .rodata : ALIGN(8) {
        *(.rodata .rodata.*)
        *(.srodata .srodata.*)
        . = ALIGN(4);
    }
    /DISCARD/ : {
        *(.eh_frame*)
        *(.comment*)
        *(.riscv.attributes*)
    }
}
