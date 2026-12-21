# PlatformIO post-build step: also write firmware.uf2 for drag-and-drop flashing on the L1.
Import("env")

def make_uf2(source, target, env):
    env.Execute(" ".join(['"$PYTHONEXE"', '"$PROJECT_DIR/tools/uf2conv/uf2conv.py"', "-f", "0xADA52840",
                          "-c", '"$BUILD_DIR/${PROGNAME}.hex"', "-o", '"$BUILD_DIR/${PROGNAME}.uf2"']))

env.AddPostAction("$BUILD_DIR/${PROGNAME}.hex", make_uf2)
