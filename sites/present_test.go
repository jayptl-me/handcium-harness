package sites

import (
	"strings"
	"testing"
)

// The pieces of this answer are from a real one, 27 Dec 2026.
func TestPresentTurnsAChatGPTAnswerIntoMarkdown(t *testing.T) {
	refs := map[string]string{
		"turn201044search0": "https://gumroad.com/pricing?utm_source=chatgpt.com",
		"turn201044search7": "https://polar.sh/resources/pricing",
	}
	in := `| Platform | Fee |
|---|---:|
| <Link url={turn201044search0.url.uri}>Gumroad</Link> | <text color="danger">10%</text> |

<caption>Checked December 27, 2026.</caption>

<card gap={3}>
  {#each [{name:"Gumroad",net:89.5},{name:"Paddle",net:94.5}] as p}
    <row align="center">
      <text weight="medium">{p.name}</text>
      <spacer/>
      **${p.net.toFixed(2)}**
    </row>
    <box height={9} background="#369C83" width={` + "`${p.net}%`" + `}/>
  {/each}
</card>

<card gap={3}>
  <row align="center">
    <icon name="award" size="3xl"/>
    <box gap=0>
      <title size="xl">Polar</title>
      <caption>Best fit for developers</caption>
    </box>
  </row>
  <divider/>
  <grid columns={2}>
    <grid-item>
      <caption>Starting cost</caption>
      <title size="2xl" tabularNums>$0/mo</title>
    </grid-item>
  </grid>
    Good for software. <Cite refs={["turn201044search7","turn201044search99"]}/>
  <button block onClick={()=>GenUI.openUrl("https://polar.sh")}>Explore Polar <icon name="arrow-up-right" size="sm"/></button>
</card>`
	got := Present(in, refs)
	for _, want := range []string{
		"| [Gumroad](https://gumroad.com/pricing) | 10% |",
		"\nChecked December 27, 2026.\n",
		"\n- Gumroad: **$89.50**\n- Paddle: **$94.50**\n",
		"\n**Polar** Best fit for developers\n",
		"\n- Starting cost **$0/mo**\n",
		"\nGood for software. ([polar.sh](https://polar.sh/resources/pricing))\n",
		"[Explore Polar](https://polar.sh)",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q", want)
		}
	}
	for _, bad := range []string{"<", "{", "turn201044", "GenUI", "\n\n\n", "\n    "} {
		if strings.Contains(got, bad) {
			t.Errorf("%q is left", bad)
		}
	}
	if t.Failed() {
		t.Log(got)
	}
}

func TestPresentLeavesEverythingElseAlone(t *testing.T) {
	for _, s := range []string{
		"Plain **Markdown** with a [link](https://a.b) and 3 < 4.",
		"A `List<String>` and List<String> in a sentence, <details> too.",
		"```jsx\n<card gap={3}>\n    <title>Hi</title>\n</card>\n```\nand `<Cite refs={[\"turn1search1\"]}/>` as code",
		"TOOL {\"name\":\"read_file\"}",
	} {
		if got := Present(s, nil); got != s {
			t.Errorf("changed:\n%q\n%q", s, got)
		}
	}
	if got := Present("See <Cite refs={[\"turn1search1\"]}/>. List<String> stays, <Chart data={[1,2]}/> goes.", nil); got != "See. List<String> stays,  goes." {
		t.Errorf("got %q", got)
	}
	if got := Present("Fact.\uE200cite\uE202turn1search1\uE201", map[string]string{"turn1search1": "https://www.x.org/p"}); got != "Fact. ([x.org](https://www.x.org/p))" {
		t.Errorf("old marks: %q", got)
	}
}
