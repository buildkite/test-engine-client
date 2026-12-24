RSpec.describe "Tomato" do
  it "is red" do
    true
  end

  it "is vegetable" do
    if ENV["TOMATO_RUNS"]
      File.open(ENV.fetch("TOMATO_RUNS"), "a") { |f| f.puts Process.pid }
    end
    if ENV["RETRY"] == "true"
      expect(true).to eq(true)
    else
      expect(true).to eq(false)
    end
  end
end
